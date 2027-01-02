package httpd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

const (
	// defaultForwardClaimTimeout caps a spoke-to-hub timed claim when the caller
	// did not supply X-Kata-Request-Timeout-Ms or a shorter context deadline.
	defaultForwardClaimTimeout = 15 * time.Second
	maxForwardClaimTimeout     = 60 * time.Second
	maxClientRequestTimeout    = time.Hour
	maxClaimAttemptHeaderLen   = 128
	maxTrackedClaimEntries     = 1024
)

type requestBudgetKey struct{}

type requestBudgetTracker struct {
	clientBudget time.Duration
	claimAttempt string
	startedAt    time.Time
	logged       atomic.Bool

	mu      sync.Mutex
	handler string
	leg     string
	detail  string
	project string
	hub     string
}

// EffectiveLogger returns the configured logger, or the default logger.
func (c Config) EffectiveLogger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

func parseRequestTimeoutHeader(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 {
		return 0
	}
	d := time.Duration(ms) * time.Millisecond
	if d > maxClientRequestTimeout {
		return maxClientRequestTimeout
	}
	return d
}

func parseClaimAttemptHeader(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxClaimAttemptHeaderLen {
		return ""
	}
	for i := range len(raw) {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return ""
		}
	}
	return raw
}

// WithRequestBudget tracks how long a request takes against the time its
// client allows, and logs slow ones. It also marks requests that change state,
// so other requests' slow reads can't hold up their lookups.
func WithRequestBudget(cfg Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tracker := &requestBudgetTracker{
			clientBudget: parseRequestTimeoutHeader(r.Header.Get(api.RequestTimeoutHeader)),
			claimAttempt: parseClaimAttemptHeader(r.Header.Get(api.ClaimAttemptHeader)),
			startedAt:    time.Now(),
		}
		ctx := context.WithValue(r.Context(), requestBudgetKey{}, tracker)
		if IsMutation(r.Method) {
			ctx = db.WithMutationRequest(ctx)
		}
		req := r.WithContext(ctx)
		next.ServeHTTP(w, req)

		if tracker.logged.Load() {
			return
		}
		elapsed := time.Since(tracker.startedAt)
		ctxErr := req.Context().Err()
		handler, leg, detail, project, hub := tracker.snapshot()
		if handler == "" && req.Pattern != "" {
			handler = req.Pattern
		}
		exceeded := tracker.clientBudget > 0 && elapsed >= tracker.clientBudget
		canceledTracked := ctxErr != nil && leg != ""
		if !exceeded && !canceledTracked {
			return
		}
		tracker.logged.Store(true)

		attrs := []any{
			"method", req.Method,
			"path", req.URL.Path,
			"elapsed", elapsed.Round(time.Millisecond),
		}
		if handler != "" {
			attrs = append(attrs, "handler", handler)
		}
		if leg != "" {
			attrs = append(attrs, "leg", leg)
		}
		if project != "" {
			attrs = append(attrs, "project", project)
		}
		if hub != "" {
			attrs = append(attrs, "hub", hub)
		}
		if detail != "" {
			attrs = append(attrs, "detail", detail)
		}
		if tracker.clientBudget > 0 {
			attrs = append(attrs, "client_budget", tracker.clientBudget)
		}
		if ctxErr != nil {
			attrs = append(attrs, "ctx_err", ctxErr)
		}
		msg := "request exceeded client budget"
		if !exceeded {
			msg = "request canceled before response"
		}
		cfg.EffectiveLogger().Warn(msg, attrs...)
	})
}

func requestBudgetTrackerFromContext(ctx context.Context) *requestBudgetTracker {
	tracker, _ := ctx.Value(requestBudgetKey{}).(*requestBudgetTracker)
	return tracker
}

func (t *requestBudgetTracker) snapshot() (handler, leg, detail, project, hub string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.handler, t.leg, t.detail, t.project, t.hub
}

// SetRequestProgress records what a request is doing, for the slow-request
// log.
func SetRequestProgress(ctx context.Context, handler, leg, detail, project, hub string) {
	tracker := requestBudgetTrackerFromContext(ctx)
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	tracker.handler = handler
	tracker.leg = leg
	tracker.detail = detail
	tracker.project = project
	tracker.hub = hub
	tracker.mu.Unlock()
}

func requestClientBudget(ctx context.Context) time.Duration {
	tracker := requestBudgetTrackerFromContext(ctx)
	if tracker == nil {
		return 0
	}
	return tracker.clientBudget
}

// ClaimAttemptFromContext returns the claim attempt ID that the client sent,
// if any.
func ClaimAttemptFromContext(ctx context.Context) string {
	tracker := requestBudgetTrackerFromContext(ctx)
	if tracker == nil {
		return ""
	}
	return tracker.claimAttempt
}

// ForwardClaimBudget chooses one deadline for a spoke-to-hub timed claim that
// accounts for time already spent in the handler and leaves headroom inside the
// caller's request budget so the daemon responds before the client times out.
func ForwardClaimBudget(ctx context.Context) time.Duration {
	if tracker := requestBudgetTrackerFromContext(ctx); tracker != nil && tracker.clientBudget > 0 {
		headroom := min(time.Second, tracker.clientBudget/5)
		elapsed := max(time.Since(tracker.startedAt), 0)
		budget := max(tracker.clientBudget-headroom-elapsed, time.Millisecond)
		return min(budget, maxForwardClaimTimeout)
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining > 0 && remaining < defaultForwardClaimTimeout {
			headroom := min(time.Second, remaining/5)
			return max(remaining-headroom, time.Millisecond)
		}
	}
	return defaultForwardClaimTimeout
}

// LogSlowForwardClaim logs a claim that took too long to reach the hub.
func LogSlowForwardClaim(
	ctx context.Context,
	cfg Config,
	leg, detail, projectName, hubHost string,
	startedAt time.Time,
	budget time.Duration,
	sent bool,
	cause error,
) {
	if tracker := requestBudgetTrackerFromContext(ctx); tracker != nil {
		tracker.logged.Store(true)
	}
	attrs := []any{
		"handler", "claimIssue",
		"leg", leg,
		"project", projectName,
		"hub", hubHost,
		"sent", sent,
		"elapsed", time.Since(startedAt).Round(time.Millisecond),
		"budget", budget,
	}
	if clientBudget := requestClientBudget(ctx); clientBudget > 0 {
		attrs = append(attrs, "client_budget", clientBudget)
	}
	if detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	if cause != nil {
		attrs = append(attrs, "err", cause)
	}
	cfg.EffectiveLogger().Warn("forwarded timed claim exceeded budget", attrs...)
}

// ClaimAttemptKey identifies one caller's claim on an issue.
type ClaimAttemptKey struct {
	IssueUID          string
	Actor             string
	CallerInstanceUID string
}

// CommittedClaimKey identifies one actor's claim on an issue.
type CommittedClaimKey struct {
	IssueUID string
	Actor    string
}

type pendingClaimAttempt struct {
	attemptID string
	hubURL    string
	recorded  time.Time
	expiresAt time.Time
}

type committedClaimAttempt struct {
	attemptID           string
	holderInstanceUID   string
	assignmentExpiresOn time.Time
	events              []db.Event
	recorded            time.Time
	expiresAt           time.Time
}

// RelayAttemptID namespaces an incoming downstream X-Kata-Claim-Attempt under
// the authenticated downstream instance so two spokes sharing an actor through
// one relay never collide or replay each other's attempts.
func RelayAttemptID(callerInstanceUID, incomingAttempt string) string {
	sum := sha256.Sum256([]byte(callerInstanceUID + "\x00" + incomingAttempt))
	return "r:" + hex.EncodeToString(sum[:16])
}

// forwardedClaimTracker correlates ambiguous spoke-to-hub --if-unowned --ttl
// attempts with exact hub commits via X-Kata-Claim-Attempt. Keying by immutable
// issue UID and actor preserves correlation across cross-project moves while
// keeping unrelated sessions and spokes strictly excluded.
type keyedLockEntry struct {
	sem  chan struct{}
	refs int
}

// keyedLocker provides context-aware per-key mutual exclusion whose lock
// channels are deleted as soon as the last holder or waiter exits, so no
// channel outlives a testing/synctest bubble.
type keyedLocker[K comparable] struct {
	mu      sync.Mutex
	entries map[K]*keyedLockEntry
}

func (l *keyedLocker[K]) lock(ctx context.Context, key K) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[K]*keyedLockEntry)
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &keyedLockEntry{sem: make(chan struct{}, 1)}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	releaseRef := func() {
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 && l.entries[key] == entry {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

type forwardedClaimTracker struct {
	mu          sync.Mutex
	maxEntries  int
	pending     map[ClaimAttemptKey]pendingClaimAttempt
	completed   map[string]time.Time
	committed   map[CommittedClaimKey]committedClaimAttempt
	unpublished map[string]map[string]struct{}

	claimLocks   keyedLocker[CommittedClaimKey]
	forwardLocks keyedLocker[ClaimAttemptKey]
	applyLocks   keyedLocker[string]
}

func newForwardedClaimTracker() *forwardedClaimTracker {
	return &forwardedClaimTracker{
		maxEntries:  maxTrackedClaimEntries,
		pending:     make(map[ClaimAttemptKey]pendingClaimAttempt),
		completed:   make(map[string]time.Time),
		committed:   make(map[CommittedClaimKey]committedClaimAttempt),
		unpublished: make(map[string]map[string]struct{}),
	}
}

func (t *forwardedClaimTracker) entryLimit() int {
	if t != nil && t.maxEntries > 0 {
		return t.maxEntries
	}
	return maxTrackedClaimEntries
}

func (t *forwardedClaimTracker) LockClaim(ctx context.Context, key CommittedClaimKey) (func(), error) {
	if t == nil {
		return func() {}, nil
	}
	return t.claimLocks.lock(ctx, key)
}

func (t *forwardedClaimTracker) LockForward(ctx context.Context, key ClaimAttemptKey) (func(), error) {
	if t == nil {
		return func() {}, nil
	}
	return t.forwardLocks.lock(ctx, key)
}

func (t *forwardedClaimTracker) LockApply(ctx context.Context, issueUID string) (func(), error) {
	if t == nil || issueUID == "" {
		return func() {}, nil
	}
	return t.applyLocks.lock(ctx, issueUID)
}

func (t *forwardedClaimTracker) AttemptFor(key ClaimAttemptKey, hubURL string, now time.Time) string {
	if t != nil {
		t.mu.Lock()
		if entry, ok := t.pending[key]; ok {
			if now.After(entry.expiresAt) {
				delete(t.pending, key)
			} else if entry.hubURL == hubURL {
				id := entry.attemptID
				t.mu.Unlock()
				return id
			}
		}
		t.mu.Unlock()
	}
	return ulid.Make().String()
}

func (t *forwardedClaimTracker) RecordPending(key ClaimAttemptKey, attemptID, hubURL string, ttl time.Duration, now time.Time) {
	if t == nil || attemptID == "" || ttl <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, exp := range t.completed {
		if now.After(exp) {
			delete(t.completed, id)
		}
	}
	if _, done := t.completed[attemptID]; done {
		return
	}
	for k, e := range t.pending {
		if now.After(e.expiresAt) {
			delete(t.pending, k)
		}
	}
	if len(t.pending) >= maxTrackedClaimEntries {
		if _, exists := t.pending[key]; !exists {
			var oldestKey ClaimAttemptKey
			var oldestTime time.Time
			first := true
			for k, e := range t.pending {
				if first || e.recorded.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.recorded
					first = false
				}
			}
			if !first {
				delete(t.pending, oldestKey)
			}
		}
	}
	t.pending[key] = pendingClaimAttempt{
		attemptID: attemptID,
		hubURL:    hubURL,
		recorded:  now,
		expiresAt: now.Add(ttl),
	}
}

func (t *forwardedClaimTracker) CompleteAttempt(key ClaimAttemptKey, attemptID string, ttl time.Duration, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, exp := range t.completed {
		if now.After(exp) {
			delete(t.completed, id)
		}
	}
	if attemptID != "" {
		if len(t.completed) >= maxTrackedClaimEntries {
			if _, exists := t.completed[attemptID]; !exists {
				var oldestID string
				var oldestExp time.Time
				first := true
				for id, exp := range t.completed {
					if first || exp.Before(oldestExp) {
						oldestID = id
						oldestExp = exp
						first = false
					}
				}
				if !first {
					delete(t.completed, oldestID)
				}
			}
		}
		t.completed[attemptID] = now.Add(max(ttl, time.Minute))
	}
	if entry, ok := t.pending[key]; ok && (attemptID == "" || entry.attemptID == attemptID) {
		delete(t.pending, key)
	}
}

func (t *forwardedClaimTracker) RecordCommitted(
	key CommittedClaimKey,
	attemptID, holderInstanceUID string,
	assignmentExpiresOn time.Time,
	events []db.Event,
	now time.Time,
) {
	if t == nil || attemptID == "" || len(events) == 0 || assignmentExpiresOn.IsZero() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.committed {
		if now.After(e.expiresAt) {
			delete(t.committed, k)
		}
	}
	if len(t.committed) >= maxTrackedClaimEntries {
		if _, exists := t.committed[key]; !exists {
			var oldestKey CommittedClaimKey
			var oldestTime time.Time
			first := true
			for k, e := range t.committed {
				if first || e.recorded.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.recorded
					first = false
				}
			}
			if !first {
				delete(t.committed, oldestKey)
			}
		}
	}
	expiresUTC := assignmentExpiresOn.UTC()
	t.committed[key] = committedClaimAttempt{
		attemptID:           attemptID,
		holderInstanceUID:   holderInstanceUID,
		assignmentExpiresOn: expiresUTC,
		events:              append([]db.Event(nil), events...),
		recorded:            now,
		expiresAt:           expiresUTC,
	}
}

func (t *forwardedClaimTracker) MatchCommitted(
	key CommittedClaimKey,
	attemptID, holderInstanceUID string,
	currentExpiry time.Time,
	now time.Time,
) ([]db.Event, bool) {
	if t == nil || attemptID == "" || currentExpiry.IsZero() {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.committed[key]
	if !ok {
		return nil, false
	}
	if now.After(entry.expiresAt) {
		delete(t.committed, key)
		return nil, false
	}
	if entry.attemptID != attemptID || entry.holderInstanceUID != holderInstanceUID {
		return nil, false
	}
	if !currentExpiry.UTC().Equal(entry.assignmentExpiresOn) {
		return nil, false
	}
	return append([]db.Event(nil), entry.events...), true
}

func (t *forwardedClaimTracker) TakeUnpublishedIssue(issueUID string) map[string]struct{} {
	if t == nil || issueUID == "" {
		return make(map[string]struct{})
	}
	t.mu.Lock()
	existing := t.unpublished[issueUID]
	delete(t.unpublished, issueUID)
	t.mu.Unlock()
	if len(existing) == 0 {
		return make(map[string]struct{})
	}
	return existing
}

func (t *forwardedClaimTracker) SetUnpublishedIssue(issueUID string, eventUIDs map[string]struct{}) {
	if t == nil || issueUID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(eventUIDs) == 0 {
		delete(t.unpublished, issueUID)
		return
	}
	if len(t.unpublished) >= t.entryLimit() {
		if _, exists := t.unpublished[issueUID]; !exists {
			for oldest := range t.unpublished {
				delete(t.unpublished, oldest)
				break
			}
		}
	}
	t.unpublished[issueUID] = eventUIDs
}
