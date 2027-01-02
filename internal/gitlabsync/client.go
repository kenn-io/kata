package gitlabsync

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/issuesync"
)

const (
	pageSize            = 100
	maxResponseBytes    = 16 << 20
	maxErrorDetailBytes = 300
	maxReadAttempts     = 4
	maxSingleRetryWait  = time.Minute
	maxTotalRetryWait   = 3 * time.Minute
	requestTimeout      = 60 * time.Second
	maxPages            = 10000
)

// TransportResolver resolves the guarded credential transport for a binding.
type TransportResolver interface {
	Transport(ctx context.Context, binding Binding, base http.RoundTripper) (http.RoundTripper, error)
}

// Fetcher opens credential-scoped sessions for one GitLab project.
type Fetcher interface {
	ForBinding(ctx context.Context, binding Binding) (Session, error)
}

// Session reads one GitLab project. A session resolved without a project ID
// can only resolve its path to a Project.
type Session interface {
	Project(ctx context.Context) (Project, error)
	Issues(ctx context.Context, since *time.Time) ([]Issue, error)
	Notes(ctx context.Context, iid int) ([]Note, error)
	// Parents reads the work item hierarchy parent of each requested iid.
	Parents(ctx context.Context, projectPath string, iids []int) (ParentData, error)
}

// StatusSession adds status-only operations. Locators come from verified rows.
type StatusSession interface {
	ReadStatus(ctx context.Context, cfg Config, issueID int64, iid int) (issuesync.StatusObservation, error)
	ReadStatuses(ctx context.Context, cfg Config, targets []StatusTarget) map[int64]StatusResult
	WriteStatus(ctx context.Context, cfg Config, issueID int64, iid int, desired string, admit func() error) (issuesync.StatusObservation, error)
	Locators(ctx context.Context, cfg Config, page int) ([]StatusTarget, int, error)
}

// StatusTarget pairs the canonical global issue ID with its project iid.
type StatusTarget struct {
	IssueID int64
	IID     int
}

// StatusResult keeps a per-issue outcome within a batch read.
type StatusResult struct {
	Observation issuesync.StatusObservation
	Err         error
}

// HTTPFetcherConfig configures the REST/GraphQL client.
type HTTPFetcherConfig struct {
	Client      *http.Client
	Credentials TransportResolver
	Now         func() time.Time
	Sleep       func(context.Context, time.Duration) error
}

// HTTPFetcher is the native GitLab API client.
type HTTPFetcher struct {
	client      *http.Client
	credentials TransportResolver
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error
	mu          sync.Mutex
	// cooldown pauses content and status requests per host and project after
	// a rate limit, so one exhausted quota does not trigger more requests.
	cooldown map[string]time.Time
}

var _ Fetcher = (*HTTPFetcher)(nil)

// NewHTTPFetcher returns a GitLab fetcher.
func NewHTTPFetcher(cfg HTTPFetcherConfig) *HTTPFetcher {
	f := &HTTPFetcher{client: cfg.Client, credentials: cfg.Credentials, now: cfg.Now, sleep: cfg.Sleep, cooldown: map[string]time.Time{}}
	if f.client == nil {
		f.client = http.DefaultClient
	}
	if f.credentials == nil {
		f.credentials = NewCredentialResolver(config.GitLabSyncConfig{}, nil)
	}
	if f.now == nil {
		f.now = time.Now
	}
	if f.sleep == nil {
		f.sleep = sleepContext
	}
	return f
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ForBinding resolves credentials once and returns a project-scoped session.
func (f *HTTPFetcher) ForBinding(ctx context.Context, binding Binding) (Session, error) {
	binding, err := normalizeBinding(binding)
	if err != nil {
		return nil, err
	}
	client := *f.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport, err := f.credentials.Transport(ctx, binding, client.Transport)
	if err != nil {
		return nil, err
	}
	client.Transport = transport
	return &httpSession{fetcher: f, binding: binding, client: &client}, nil
}

type httpSession struct {
	fetcher         *HTTPFetcher
	binding         Binding
	client          *http.Client
	verifiedProject bool
}

var (
	_ Session       = (*httpSession)(nil)
	_ StatusSession = (*httpSession)(nil)
)

func (s *httpSession) apiURL(segments []string, query url.Values) string {
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		escaped[i] = url.PathEscape(segment)
	}
	u := url.URL{Scheme: "https", Host: s.binding.Host, RawPath: "/api/v4/" + strings.Join(escaped, "/")}
	u.Path, _ = url.PathUnescape(u.RawPath)
	u.RawQuery = query.Encode()
	return u.String()
}

func (s *httpSession) projectSegments(rest ...string) ([]string, error) {
	if s.binding.ProjectID <= 0 {
		return nil, fmt.Errorf("GitLab session has no verified project ID")
	}
	return append([]string{"projects", strconv.FormatInt(s.binding.ProjectID, 10)}, rest...), nil
}

func (s *httpSession) cooldownKey() string {
	return s.binding.Host + "/" + strconv.FormatInt(s.binding.ProjectID, 10)
}

func (f *HTTPFetcher) deferRequests(key string, wait time.Duration) {
	if wait <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if until := f.now().Add(wait); until.After(f.cooldown[key]) {
		f.cooldown[key] = until
	}
}

func (f *HTTPFetcher) cooldownError(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if wait := f.cooldown[key].Sub(f.now()); wait > 0 {
		return &issuesync.StatusError{Message: "GitLab requests are cooling down after a rate limit", RetryAfter: wait, RateLimited: true}
	}
	return nil
}

func retryWait(header http.Header, now time.Time) time.Duration {
	if wait, ok := httpurl.RetryAfterWait(header.Get("Retry-After"), now); ok {
		return wait
	}
	if reset, err := strconv.ParseInt(strings.TrimSpace(header.Get("RateLimit-Reset")), 10, 64); err == nil {
		return max(time.Unix(reset, 0).Sub(now), 0)
	}
	return 0
}

// request performs one HTTP exchange without retry. The response body is
// bounded, and failures carry only a redacted GitLab message.
type request struct {
	method   string
	url      string
	body     any
	out      any
	resource string
	admit    func() error
}

func (s *httpSession) do(ctx context.Context, r request) (http.Header, error) {
	if err := s.fetcher.cooldownError(s.cooldownKey()); err != nil {
		return nil, err
	}
	var payload io.Reader = http.NoBody
	if r.body != nil {
		encoded, err := json.Marshal(r.body)
		if err != nil {
			return nil, fmt.Errorf("encode %s request: %w", r.resource, err)
		}
		payload = bytes.NewReader(encoded)
	}
	attemptCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	mutation := r.method != http.MethodGet && r.admit != nil
	attemptCtx, sent := issuesync.TrackRequestWrite(attemptCtx)
	req, err := http.NewRequestWithContext(attemptCtx, r.method, r.url, payload)
	if err != nil {
		return nil, fmt.Errorf("create %s request", r.resource)
	}
	req.Header.Set("Accept", "application/json")
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutation {
		if err := r.admit(); err != nil {
			return nil, err
		}
		if err := attemptCtx.Err(); err != nil {
			return nil, err
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if mutation && sent() {
				// GitLab may still apply the write; keep the claim fenced
				// until stale recovery re-reads it.
				return nil, &issuesync.StatusError{Message: r.resource + " outcome unknown after cancellation", Ambiguous: true, Cause: ctxErr}
			}
			return nil, ctxErr
		}
		return nil, &issuesync.StatusError{Message: fmt.Sprintf("%s request failed: %s", r.resource, s.redact(transportReason(err))), Ambiguous: mutation && sent(), Cause: errTransport}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	headers := resp.Header.Clone()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil || len(raw) > maxResponseBytes {
			return headers, &issuesync.StatusError{Message: fmt.Sprintf("invalid %s response", r.resource), HTTPStatus: resp.StatusCode, Ambiguous: mutation}
		}
		if err := json.Unmarshal(raw, r.out); err != nil {
			return headers, &issuesync.StatusError{Message: fmt.Sprintf("decode %s response", r.resource), HTTPStatus: resp.StatusCode, Ambiguous: mutation}
		}
		return headers, nil
	}
	limited := resp.StatusCode == http.StatusTooManyRequests
	wait := retryWait(headers, s.fetcher.now())
	if limited {
		if wait == 0 {
			wait = time.Second
		}
		s.fetcher.deferRequests(s.cooldownKey(), wait)
	}
	message := fmt.Sprintf("%s request failed: HTTP %d", r.resource, resp.StatusCode)
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		message += " (redirect refused; GitLab credentials never follow redirects)"
	} else if detail := errorDetail(raw, s.redact); detail != "" {
		message += ": " + detail
	}
	retryable := limited || resp.StatusCode >= 500
	return headers, &issuesync.StatusError{
		Message:     message,
		HTTPStatus:  resp.StatusCode,
		RetryAfter:  wait,
		RateLimited: limited,
		AuthFailure: resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden,
		Ambiguous:   mutation && resp.StatusCode >= 500,
		Blocked:     !retryable && resp.StatusCode != http.StatusConflict,
	}
}

var errTransport = errors.New("GitLab transport failure")

func transportReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		// url.Error repeats the full URL; the guard error text is already safe.
		return urlErr.Err.Error()
	}
	return err.Error()
}

// redact removes the session's exact credential, then known token shapes.
func (s *httpSession) redact(text string) string {
	if r, ok := s.client.Transport.(secretRedactor); ok {
		text = r.redactSecret(text)
	}
	return redactTokenMaterial(text)
}

func errorDetail(raw []byte, redact func(string) string) string {
	var body struct {
		Message jsontext.Value `json:"message"`
		Error   string         `json:"error"`
	}
	detail := ""
	if json.Unmarshal(raw, &body) == nil {
		var text string
		switch {
		case json.Unmarshal(body.Message, &text) == nil:
			detail = text
		case len(body.Message) > 0:
			detail = string(body.Message)
		default:
			detail = body.Error
		}
	}
	detail = strings.Join(strings.Fields(redact(detail)), " ")
	if len(detail) > maxErrorDetailBytes {
		detail = textcut.PrefixBytes(detail, maxErrorDetailBytes) + "…"
	}
	return detail
}

// read retries non-mutating requests after transport failures, 5xx, and
// rate limits within a bounded budget. Mutations never use this path.
func (s *httpSession) read(ctx context.Context, r request) (http.Header, error) {
	var slept time.Duration
	for attempt := 1; ; attempt++ {
		headers, err := s.do(ctx, r)
		if err == nil {
			issuesync.ReportActivity(ctx)
		}
		if err == nil || attempt >= maxReadAttempts || ctx.Err() != nil {
			return headers, err
		}
		var status *issuesync.StatusError
		if !errors.As(err, &status) || !status.RateLimited && status.HTTPStatus < 500 && !errors.Is(err, errTransport) {
			return headers, err
		}
		wait := max(status.RetryAfter, time.Duration(attempt)*time.Second)
		if wait > maxSingleRetryWait || slept+wait > maxTotalRetryWait {
			return headers, err
		}
		if err := s.fetcher.sleep(ctx, wait); err != nil {
			return headers, err
		}
		slept += wait
		s.fetcher.clearCooldown(s.cooldownKey())
	}
}

func (s *httpSession) get(ctx context.Context, rawURL, resource string, out any) (http.Header, error) {
	return s.read(ctx, request{method: http.MethodGet, url: rawURL, out: out, resource: resource})
}

func (f *HTTPFetcher) clearCooldown(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cooldown[key].After(f.now()) {
		delete(f.cooldown, key)
	}
}

// pages follows Link rel="next" within the guarded project scope.
func pages[T any](ctx context.Context, s *httpSession, first, resource, phase string) ([]T, error) {
	var out []T
	next := first
	for page := 0; next != ""; page++ {
		if page >= maxPages {
			return nil, fmt.Errorf("%s exceeds %d pages", resource, maxPages)
		}
		var rows []T
		headers, err := s.get(ctx, next, resource, &rows)
		if err != nil {
			return nil, err
		}
		if rows == nil {
			return nil, fmt.Errorf("invalid %s page", resource)
		}
		out = append(out, rows...)
		if phase != "" {
			issuesync.ReportProgress(ctx, phase, len(out), 0)
		}
		next, err = nextLink(next, headers.Get("Link"))
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func nextLink(current, header string) (string, error) {
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		end := strings.Index(part, ">")
		if !strings.HasPrefix(part, "<") || end <= 1 {
			continue
		}
		for param := range strings.SplitSeq(part[end+1:], ";") {
			if p := strings.TrimSpace(param); p == `rel="next"` || p == "rel=next" {
				base, err := url.Parse(current)
				if err != nil {
					return "", err
				}
				ref, err := url.Parse(part[1:end])
				if err != nil {
					return "", fmt.Errorf("invalid GitLab next page link")
				}
				resolved := base.ResolveReference(ref)
				if resolved.Scheme != base.Scheme || !strings.EqualFold(resolved.Host, base.Host) {
					return "", fmt.Errorf("GitLab next page link leaves %s", base.Host)
				}
				return resolved.String(), nil
			}
		}
	}
	return "", nil
}

// Project reads the bound project by numeric ID, or resolves a path when the
// session has no ID yet.
func (s *httpSession) Project(ctx context.Context) (Project, error) {
	segments := []string{"projects", s.binding.ProjectPath}
	if s.binding.ProjectID > 0 {
		segments, _ = s.projectSegments()
	}
	var p Project
	if _, err := s.get(ctx, s.apiURL(segments, nil), "GitLab project", &p); err != nil {
		return Project{}, err
	}
	if p.ID <= 0 || (s.binding.ProjectID > 0 && p.ID != s.binding.ProjectID) {
		return Project{}, fmt.Errorf("GitLab project identity mismatch")
	}
	if _, err := NormalizeProjectPath(p.PathWithNamespace); err != nil {
		return Project{}, fmt.Errorf("GitLab project path_with_namespace is invalid")
	}
	return p, nil
}

// Issues lists every issue-type work item visible through the Issues API,
// oldest update first. Confidential issues are excluded server-side.
func (s *httpSession) Issues(ctx context.Context, since *time.Time) ([]Issue, error) {
	segments, err := s.projectSegments("issues")
	if err != nil {
		return nil, err
	}
	query := url.Values{"scope": {"all"}, "state": {"all"}, "order_by": {"updated_at"}, "sort": {"asc"}, "per_page": {strconv.Itoa(pageSize)}, "confidential": {"false"}}
	if since != nil {
		query.Set("updated_after", since.UTC().Format(time.RFC3339))
	}
	rows, err := pages[Issue](ctx, s, s.apiURL(segments, query), "GitLab issues", "issues")
	if err != nil {
		return nil, err
	}
	// Offset pages ordered by updated_at shift when an issue changes mid-list,
	// so one issue can appear twice. Keep its newest row once.
	out := make([]Issue, 0, len(rows))
	seen := make(map[int64]int, len(rows))
	for _, row := range rows {
		if row.Confidential {
			continue
		}
		if row.ID <= 0 || row.IID <= 0 || row.ProjectID != s.binding.ProjectID {
			return nil, fmt.Errorf("GitLab issue row is outside the bound project or lacks identity")
		}
		if at, ok := seen[row.ID]; ok {
			if row.UpdatedAt != nil && (out[at].UpdatedAt == nil || row.UpdatedAt.After(*out[at].UpdatedAt)) {
				out[at] = row
			}
			continue
		}
		seen[row.ID] = len(out)
		out = append(out, row)
	}
	return out, nil
}

// Notes lists one issue's notes in creation order.
func (s *httpSession) Notes(ctx context.Context, iid int) ([]Note, error) {
	if iid <= 0 {
		return nil, fmt.Errorf("GitLab issue iid must be positive")
	}
	segments, err := s.projectSegments("issues", strconv.Itoa(iid), "notes")
	if err != nil {
		return nil, err
	}
	query := url.Values{"sort": {"asc"}, "order_by": {"created_at"}, "per_page": {strconv.Itoa(pageSize)}}
	return pages[Note](ctx, s, s.apiURL(segments, query), "GitLab notes for issue "+strconv.Itoa(iid), "")
}

func (s *httpSession) statusIssueURL(iid int) (string, error) {
	segments, err := s.projectSegments("issues", strconv.Itoa(iid))
	if err != nil {
		return "", err
	}
	return s.apiURL(segments, nil), nil
}

func (s *httpSession) checkStatusScope(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Host != s.binding.Host || cfg.ProjectID != s.binding.ProjectID {
		return &issuesync.StatusError{Message: "GitLab status requires the bound project", Blocked: true}
	}
	return nil
}

func (s *httpSession) verifyStatusProject(ctx context.Context) error {
	if s.verifiedProject {
		return nil
	}
	if _, err := s.Project(ctx); err != nil {
		return err
	}
	s.verifiedProject = true
	return nil
}

func validateStatusRow(row Issue, issueID int64, iid int, projectID int64) error {
	if row.ID != issueID || row.IID != iid || row.ProjectID != projectID {
		return &issuesync.StatusError{Message: "GitLab status issue identity changed", Blocked: true}
	}
	if row.Moved() {
		return &issuesync.StatusError{
			Message: fmt.Sprintf("GitLab issue #%d was moved to another project (moved_to_id %d)", row.IID, *row.MovedToID),
			Blocked: true,
		}
	}
	if row.State != "opened" && row.State != "closed" || row.UpdatedAt == nil || row.UpdatedAt.IsZero() {
		return &issuesync.StatusError{Message: "GitLab status observation has invalid state or version", Blocked: true}
	}
	return nil
}

func statusObservation(row Issue) issuesync.StatusObservation {
	raw := row.State
	obs := issuesync.StatusObservation{RawStatus: &raw, Status: issueStatus(row), Version: row.UpdatedAt.UTC(), Locator: strconv.Itoa(row.IID)}
	if obs.Status == "closed" {
		obs.ClosedReason = "done"
		obs.ClosedAt = row.ClosedAt
	}
	return obs
}

// ReadStatus reads one issue and verifies its global and project identity.
func (s *httpSession) ReadStatus(ctx context.Context, cfg Config, issueID int64, iid int) (issuesync.StatusObservation, error) {
	if err := s.checkStatusScope(cfg); err != nil {
		return issuesync.StatusObservation{}, err
	}
	if issueID <= 0 || iid <= 0 {
		return issuesync.StatusObservation{}, &issuesync.StatusError{Message: "GitLab status requires a verified issue locator", Blocked: true}
	}
	if err := s.verifyStatusProject(ctx); err != nil {
		return issuesync.StatusObservation{}, err
	}
	target, err := s.statusIssueURL(iid)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	var row Issue
	if _, err := s.do(ctx, request{method: http.MethodGet, url: target, out: &row, resource: "GitLab issue status"}); err != nil {
		return issuesync.StatusObservation{}, err
	}
	if err := validateStatusRow(row, issueID, iid, cfg.ProjectID); err != nil {
		return issuesync.StatusObservation{}, err
	}
	return statusObservation(row), nil
}

// ReadStatuses reads up to one page of mapped issues in a single request.
// A failed batch returns nil so each item falls back to ReadStatus.
func (s *httpSession) ReadStatuses(ctx context.Context, cfg Config, targets []StatusTarget) map[int64]StatusResult {
	if s.checkStatusScope(cfg) != nil || len(targets) == 0 || len(targets) > pageSize || s.verifyStatusProject(ctx) != nil {
		return nil
	}
	segments, err := s.projectSegments("issues")
	if err != nil {
		return nil
	}
	query := url.Values{"scope": {"all"}, "state": {"all"}, "per_page": {strconv.Itoa(pageSize)}}
	for _, t := range targets {
		query.Add("iids[]", strconv.Itoa(t.IID))
	}
	var rows []Issue
	if _, err := s.do(ctx, request{method: http.MethodGet, url: s.apiURL(segments, query), out: &rows, resource: "GitLab issue statuses"}); err != nil || rows == nil {
		return nil
	}
	byIID := make(map[int]Issue, len(rows))
	for _, row := range rows {
		byIID[row.IID] = row
	}
	results := make(map[int64]StatusResult, len(targets))
	for _, t := range targets {
		row, ok := byIID[t.IID]
		if !ok {
			// Absent rows fall back to a single read, which distinguishes a
			// deleted issue from one the batch did not return.
			continue
		}
		if err := validateStatusRow(row, t.IssueID, t.IID, cfg.ProjectID); err != nil {
			results[t.IssueID] = StatusResult{Err: err}
			continue
		}
		results[t.IssueID] = StatusResult{Observation: statusObservation(row)}
	}
	return results
}

// WriteStatus sends at most one state_event and verifies it by a fresh read.
func (s *httpSession) WriteStatus(ctx context.Context, cfg Config, issueID int64, iid int, desired string, admit func() error) (issuesync.StatusObservation, error) {
	var zero issuesync.StatusObservation
	if cfg.StatusSync != "two-way" || admit == nil || (desired != "open" && desired != "closed") {
		return zero, &issuesync.StatusError{Message: "GitLab status writes require two-way mode, valid state, and delivery admission", Blocked: true}
	}
	observed, err := s.ReadStatus(ctx, cfg, issueID, iid)
	if err != nil || observed.Status == desired {
		return observed, err
	}
	event := "close"
	if desired == "open" {
		event = "reopen"
	}
	target, err := s.statusIssueURL(iid)
	if err != nil {
		return zero, err
	}
	var row Issue
	if _, err := s.do(ctx, request{method: http.MethodPut, url: target, body: map[string]string{"state_event": event}, out: &row, resource: "GitLab issue status update", admit: admit}); err != nil {
		return zero, err
	}
	if row.ID != issueID || row.IID != iid || row.ProjectID != cfg.ProjectID {
		return zero, &issuesync.StatusError{Message: "GitLab status response has wrong object identity", Ambiguous: true}
	}
	observed, err = s.ReadStatus(ctx, cfg, issueID, iid)
	if err != nil || observed.Status != desired {
		return zero, &issuesync.StatusError{Message: "GitLab status write could not be verified", Ambiguous: true, Cause: err}
	}
	return observed, nil
}

// Locators reads one 100-row page of verified issue locators regardless of
// the content cutoff. A next page of zero ends the lap.
func (s *httpSession) Locators(ctx context.Context, cfg Config, page int) ([]StatusTarget, int, error) {
	if err := s.checkStatusScope(cfg); err != nil {
		return nil, 0, err
	}
	if page <= 0 {
		return nil, 0, fmt.Errorf("GitLab locator page must be positive")
	}
	if err := s.verifyStatusProject(ctx); err != nil {
		return nil, 0, err
	}
	segments, err := s.projectSegments("issues")
	if err != nil {
		return nil, 0, err
	}
	query := url.Values{"scope": {"all"}, "state": {"all"}, "order_by": {"created_at"}, "sort": {"asc"}, "per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}}
	var rows []Issue
	headers, err := s.do(ctx, request{method: http.MethodGet, url: s.apiURL(segments, query), out: &rows, resource: "GitLab issue locators"})
	if err != nil {
		return nil, 0, err
	}
	if rows == nil || len(rows) > pageSize {
		return nil, 0, fmt.Errorf("invalid bounded GitLab locator response")
	}
	out := make([]StatusTarget, 0, len(rows))
	seen := map[int64]bool{}
	for _, row := range rows {
		if row.ID <= 0 || row.IID <= 0 || row.ProjectID != cfg.ProjectID || seen[row.ID] {
			return nil, 0, fmt.Errorf("invalid GitLab locator identity")
		}
		seen[row.ID] = true
		out = append(out, StatusTarget{IssueID: row.ID, IID: row.IID})
	}
	next, _ := strconv.Atoi(strings.TrimSpace(headers.Get("X-Next-Page")))
	if next <= page {
		next = 0
	}
	return out, next, nil
}
