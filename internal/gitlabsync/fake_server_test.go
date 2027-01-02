package gitlabsync

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

const fakeToken = "glpat-fixture-token-value"

// fakeGitLab is a fixture GitLab API on a local TLS listener. Handlers follow
// the REST and GraphQL shapes verified against gitlab.com.
type fakeGitLab struct {
	t        *testing.T
	server   *httptest.Server
	host     string
	mu       sync.Mutex
	project  Project
	issues   []Issue
	notes    map[int][]Note
	parents  map[int]string // iid -> parent gid; "" means no parent
	external map[int]bool   // iid -> parent outside the project
	// noHierarchy makes GraphQL reject the hierarchy fields like an old host.
	noHierarchy bool
	// failures maps "METHOD path" to queued status codes returned before success.
	failures map[string][]int
	requests []fakeRequest
	writes   []string
	now      func() time.Time
	pageSize int
	slept    []time.Duration
	// hold runs inside a matching request after GitLab applied it and before
	// the response, with the fixture lock released.
	hold func(method, path string, r *http.Request)
	// answerProjectID, when set, is the ID a successful project read returns
	// while routes stay on project.ID, like a host serving another project.
	answerProjectID int64
	// token is the credential the fixture accepts; it defaults to fakeToken.
	token string
	// graphQLError, when set, is returned as a GraphQL error message.
	graphQLError string
}

type fakeRequest struct {
	Method string
	Path   string
	Query  url.Values
	Auth   string
}

func newFakeGitLab(t *testing.T) *fakeGitLab {
	t.Helper()
	f := &fakeGitLab{
		t:        t,
		project:  Project{ID: 4242, PathWithNamespace: "example-group/sub-group/example-project", WebURL: "https://gitlab.example/example-group/sub-group/example-project"},
		notes:    map[int][]Note{},
		parents:  map[int]string{},
		external: map[int]bool{},
		failures: map[string][]int{},
		now:      time.Now,
		pageSize: 2,
		token:    fakeToken,
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	u, err := url.Parse(f.server.URL)
	require.NoError(t, err)
	f.host = u.Host
	t.Setenv(AllowedHostsEnv, f.host)
	return f
}

// fetcher returns the real client wired to the fixture with an env token and
// a fake clock that sleeps advance.
func (f *fakeGitLab) fetcher(t *testing.T) *HTTPFetcher {
	t.Setenv("EXAMPLE_GITLAB_TOKEN", f.token)
	resolver := NewCredentialResolver(config.GitLabSyncConfig{TokenEnv: "EXAMPLE_GITLAB_TOKEN", TokenHost: f.host}, failingRunner{t: t}) //nolint:gosec // G101: env var name and host selector, not credentials.
	var clockMu sync.Mutex
	clock := time.Now()
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	sleep := func(_ context.Context, d time.Duration) error {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
		f.slept = append(f.slept, d)
		return nil
	}
	return NewHTTPFetcher(HTTPFetcherConfig{Client: f.server.Client(), Credentials: resolver, Now: now, Sleep: sleep})
}

func (f *fakeGitLab) config(prefix bool, mode string) Config {
	return Config{Host: f.host, ProjectPath: f.project.PathWithNamespace, ProjectID: f.project.ID, TitlePrefix: new(prefix), StatusSync: mode}
}

type failingRunner struct{ t *testing.T }

func (r failingRunner) Run(context.Context, string, ...string) ([]byte, error) {
	r.t.Error("glab must not run when the env token matches the host")
	return nil, fmt.Errorf("unexpected glab")
}

func (f *fakeGitLab) addIssue(iid int, title, state string, updated time.Time) *Issue {
	f.mu.Lock()
	defer f.mu.Unlock()
	created := updated.Add(-time.Hour)
	desc := "Body of " + title
	issue := Issue{
		ID: int64(900000 + iid), IID: iid, ProjectID: f.project.ID, Title: title, Description: &desc, State: state, IssueType: "issue",
		WebURL: f.project.WebURL + "/-/issues/" + strconv.Itoa(iid), Author: &User{Username: "example-author"},
		Assignees: []User{{Username: "example-owner"}, {Username: "second-owner"}}, Labels: []string{"Bug", "priority::high"},
		CreatedAt: &created, UpdatedAt: new(updated),
	}
	if state == "closed" {
		issue.ClosedAt = new(updated)
	}
	f.issues = append(f.issues, issue)
	return &f.issues[len(f.issues)-1]
}

func (f *fakeGitLab) update(iid int, mutate func(*Issue)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.issues {
		if f.issues[i].IID == iid {
			mutate(&f.issues[i])
		}
	}
}

func (f *fakeGitLab) fail(method, path string, codes ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[method+" "+path] = append(f.failures[method+" "+path], codes...)
}

func (f *fakeGitLab) requestsTo(method, prefix string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeGitLab) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.EscapedPath()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: path, Query: r.URL.Query(), Auth: r.Header.Get("Authorization")})
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "401 Unauthorized"})
		return
	}
	key := r.Method + " " + path
	if queue := f.failures[key]; len(queue) > 0 {
		f.failures[key] = queue[1:]
		code := queue[0]
		switch {
		case code == http.StatusTooManyRequests:
			w.Header().Set("Retry-After", "5")
			writeJSON(w, code, map[string]string{"message": "Retry later"})
		case code >= 300 && code < 400:
			w.Header().Set("Location", "https://elsewhere.example/api/v4/projects/1")
			w.WriteHeader(code)
		default:
			// Upstream errors can echo a credential in many shapes.
			writeJSON(w, code, map[string]string{"message": "fixture failure with Bearer " + f.token + " access_token=" + f.token + " raw " + f.token})
		}
		return
	}
	projectID := strconv.FormatInt(f.project.ID, 10)
	escapedPath := url.PathEscape(f.project.PathWithNamespace)
	switch {
	case r.Method == http.MethodGet && (path == "/api/v4/projects/"+projectID || strings.EqualFold(path, "/api/v4/projects/"+escapedPath)):
		answer := f.project
		if f.answerProjectID != 0 {
			answer.ID = f.answerProjectID
		}
		writeJSON(w, http.StatusOK, answer)
	case r.Method == http.MethodGet && path == "/api/v4/projects/"+projectID+"/issues":
		f.listIssues(w, r)
	case strings.HasPrefix(path, "/api/v4/projects/"+projectID+"/issues/"):
		rest := strings.Split(strings.TrimPrefix(path, "/api/v4/projects/"+projectID+"/issues/"), "/")
		iid, _ := strconv.Atoi(rest[0])
		idx := slices.IndexFunc(f.issues, func(i Issue) bool { return i.IID == iid })
		if idx < 0 {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Not found"})
			return
		}
		switch {
		case len(rest) == 2 && rest[1] == "notes" && r.Method == http.MethodGet:
			f.page(w, r, f.notes[iid])
		case len(rest) == 1 && r.Method == http.MethodGet:
			row := f.issues[idx]
			f.release(r)
			writeJSON(w, http.StatusOK, row)
		case len(rest) == 1 && r.Method == http.MethodPut:
			var body struct {
				StateEvent string `json:"state_event"`
			}
			raw, _ := io.ReadAll(r.Body)
			require.NoError(f.t, json.Unmarshal(raw, &body))
			f.writes = append(f.writes, fmt.Sprintf("%d:%s", iid, body.StateEvent))
			now := f.now().UTC()
			switch body.StateEvent {
			case "close":
				f.issues[idx].State, f.issues[idx].ClosedAt = "closed", &now
			case "reopen":
				f.issues[idx].State, f.issues[idx].ClosedAt, f.issues[idx].MovedToID = "opened", nil, nil
			}
			f.issues[idx].UpdatedAt = &now
			f.release(r)
			writeJSON(w, http.StatusOK, f.issues[idx])
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Not found"})
		}
	case r.Method == http.MethodPost && path == "/api/graphql":
		f.graphQL(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Not found"})
	}
}

// release runs the hold hook without the fixture lock, so the hook can block
// until the client abandons the request.
func (f *fakeGitLab) release(r *http.Request) {
	if f.hold == nil {
		return
	}
	hold := f.hold
	f.mu.Unlock()
	defer f.mu.Lock()
	hold(r.Method, r.URL.EscapedPath(), r)
}

func (f *fakeGitLab) listIssues(w http.ResponseWriter, r *http.Request) {
	f.release(r)
	q := r.URL.Query()
	rows := make([]Issue, 0, len(f.issues))
	var after time.Time
	if v := q.Get("updated_after"); v != "" {
		var err error
		after, err = time.Parse(time.RFC3339, v)
		require.NoError(f.t, err)
	}
	iids := q["iids[]"]
	for _, issue := range f.issues {
		if !after.IsZero() && issue.UpdatedAt.Before(after) {
			continue
		}
		if q.Get("confidential") == "false" && issue.Confidential {
			continue
		}
		if len(iids) > 0 && !slices.Contains(iids, strconv.Itoa(issue.IID)) {
			continue
		}
		rows = append(rows, issue)
	}
	if q.Get("order_by") == "updated_at" {
		slices.SortStableFunc(rows, func(a, b Issue) int { return a.UpdatedAt.Compare(*b.UpdatedAt) })
	}
	f.page(w, r, rows)
}

func page[T any](f *fakeGitLab, w http.ResponseWriter, r *http.Request, rows []T) {
	q := r.URL.Query()
	n, _ := strconv.Atoi(q.Get("page"))
	if n <= 0 {
		n = 1
	}
	start := min((n-1)*f.pageSize, len(rows))
	end := min(start+f.pageSize, len(rows))
	if end < len(rows) {
		next := *r.URL
		q.Set("page", strconv.Itoa(n+1))
		next.RawQuery = q.Encode()
		next.Scheme, next.Host = "https", r.Host
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <%s>; rel="first"`, next.String(), r.URL.String()))
		w.Header().Set("X-Next-Page", strconv.Itoa(n+1))
	} else {
		w.Header().Set("X-Next-Page", "")
	}
	writeJSON(w, http.StatusOK, rows[start:end])
}

func (f *fakeGitLab) page(w http.ResponseWriter, r *http.Request, rows any) {
	switch v := rows.(type) {
	case []Issue:
		page(f, w, r, v)
	case []Note:
		if v == nil {
			v = []Note{}
		}
		page(f, w, r, v)
	}
}

func (f *fakeGitLab) graphQL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string `json:"query"`
		Variables struct {
			FullPath string   `json:"fullPath"`
			IIDs     []string `json:"iids"`
		} `json:"variables"`
	}
	raw, _ := io.ReadAll(r.Body)
	require.NoError(f.t, json.Unmarshal(raw, &body))
	require.Equal(f.t, hierarchyQuery, body.Query)
	if f.graphQLError != "" {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": f.graphQLError}}})
		return
	}
	if f.noHierarchy {
		writeJSON(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "Field 'workItems' doesn't exist on type 'Project'"}}})
		return
	}
	nodes := []map[string]any{}
	for _, name := range body.Variables.IIDs {
		iid, _ := strconv.Atoi(name)
		idx := slices.IndexFunc(f.issues, func(i Issue) bool { return i.IID == iid })
		if idx < 0 {
			continue
		}
		var parent any
		if gid := f.parents[iid]; gid != "" {
			ns := f.project.PathWithNamespace
			if f.external[iid] {
				ns = "example-group"
			}
			parent = map[string]any{"id": gid, "namespace": map[string]string{"fullPath": ns}}
		}
		nodes = append(nodes, map[string]any{
			"id": fmt.Sprintf("gid://gitlab/WorkItem/%d", f.issues[idx].ID), "iid": name,
			"widgets": []map[string]any{{"type": "ASSIGNEES"}, {"type": "HIERARCHY", "parent": parent}},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"project": map[string]any{
		"id": fmt.Sprintf("gid://gitlab/Project/%d", f.project.ID), "workItems": map[string]any{"nodes": nodes},
	}}})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.MarshalWrite(w, v)
}
