package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// httptestServerHandle bundles a httptest.Server with the on-disk workspace
// directory the server was bootstrapped against. The ts field is typed as
// any to keep cross-helper imports loose; tests cast to *httptest.Server.
type httptestServerHandle struct {
	ts  any // *httptest.Server, but kept generic to avoid import cycles in helpers
	dir string
	db  *sqlitestore.Store
}

// DB returns the *sqlitestore.Store the test server is wired against, so a test can
// reach below the HTTP surface to set up state (e.g. soft-delete an issue
// before retrying create-with-idempotency-key).
func (h *httptestServerHandle) DB() *sqlitestore.Store { return h.db }

// serverOption mutates a daemon.Config before the test server starts.
// Used by helpers that wire a fresh server (e.g. newServerWithGitWorkspace,
// bootstrapProject) so callers can install non-default plumbing such as a
// recording hooks sink without having to duplicate the bootstrap dance.
type serverOption func(*httpd.Config)

// withHooksSink installs sink as the daemon's hooks.Sink so tests can observe
// every Enqueue call without spinning up the real dispatcher.
func withHooksSink(sink hooks.Sink) serverOption {
	return func(c *httpd.Config) { c.Hooks = sink }
}

// withBroadcaster installs b as the daemon's EventBroadcaster so tests can
// subscribe before invoking handlers that should broadcast mutation events.
func withBroadcaster(b *httpd.EventBroadcaster) serverOption {
	return func(c *httpd.Config) { c.Broadcaster = b }
}

// issueURL returns the URL for a specific issue under a project. The int64
// parameter is the issue's row id (e.g. from bootstrapProjectWithIssue);
// the helper resolves it to the issue's short_id via the active
// handle set by bootstrapProjectWithIssue. Tests that bootstrap on their
// own should call issueURLRef directly. Falls back to formatting the
// id as a string when no handle is registered (preserves negative-path
// tests like "/issues/9999" that intentionally point at no row).
func issueURL(projectID int64, issueID int64, suffix string) string {
	ref := fmt.Sprintf("%d", issueID)
	if currentHandleForIssueURL != nil {
		issue, err := currentHandleForIssueURL.DB().IssueByID(context.Background(), issueID)
		if err == nil && issue.ShortID != "" {
			ref = issue.ShortID
		}
	}
	return daemontest.IssueURLRef(projectID, ref, suffix)
}

// issueRefByID returns the short_id of an issue by its row id. Helper for
// tests that need to call the surface API with a wire-format ref.
func issueRefByID(t *testing.T, h *httptestServerHandle, issueID int64) string {
	t.Helper()
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	return issue.ShortID
}

// linkPeerTest mirrors api.LinkPeer for test JSON decoding. UID is the
// canonical reference; ShortID is the rendered display value.
type linkPeerTest struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Project     string `json:"project"`
	QualifiedID string `json:"qualified_id"`
	Status      string `json:"status"`
}

// issueShortIDFromCreate decodes the short_id field from a /issues POST
// response. Tests use this to capture the newly-minted short_id and feed it
// back as a ref to subsequent links_delta / link API calls.
func issueShortIDFromCreate(t *testing.T, bs []byte) string {
	t.Helper()
	var out struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &out))
	require.NotEmpty(t, out.Issue.ShortID, "create response missing short_id: %s", string(bs))
	return out.Issue.ShortID
}

// bootstrapProject spins up a fresh server with a local workspace binding,
// returning the handle and the project rowid. Used as a shared setup for
// handler tests that need a project, not the project-init path itself. Tests
// for git/init behavior should use newServerWithGitWorkspace directly.
func bootstrapProject(t *testing.T, opts ...serverOption) (*httptestServerHandle, int64) {
	t.Helper()
	h, projectID := newServerWithLocalWorkspace(t, "kata", opts...)
	// Register the handle so issueURL can look up issue.short_id at request
	// time without each test passing the handle in. Tests in this package
	// don't run in parallel, so a single pointer is enough; t.Cleanup
	// wipes it between tests.
	currentHandleForIssueURL = h
	t.Cleanup(func() {
		if currentHandleForIssueURL == h {
			currentHandleForIssueURL = nil
		}
	})
	return h, projectID
}

// bootstrapProjectWithIssue runs bootstrapProject and additionally posts a
// minimal issue. Returns the handle, the cast *httptest.Server, the
// project rowid, and the seeded issue's row id. The fourth return value
// is treated as the issue ref in tests via issueURL — the helper looks up
// the row's short_id and substitutes it into the URL.
func bootstrapProjectWithIssue(t *testing.T) (*httptestServerHandle, *httptest.Server, int64, int64) {
	t.Helper()
	h, pid := bootstrapProject(t)
	ts := h.ts.(*httptest.Server)
	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "x", "title": "x"})
	require.Equalf(t, 200, resp.StatusCode, "seed issue: %s", string(bs))
	var body struct {
		Issue struct {
			ID int64 `json:"id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(bs, &body))
	return h, ts, pid, body.Issue.ID
}

// currentHandleForIssueURL is set by bootstrapProjectWithIssue so issueURL
// can look up an int64 issue id → short_id at request time. Tests run
// sequentially within a package by default; t.Cleanup wipes the pointer
// after each test so the global never leaks between tests.
var currentHandleForIssueURL *httptestServerHandle

// testDBHandle bundles a fresh *sqlitestore.Store and a started-at timestamp for daemon
// server tests.
type testDBHandle struct {
	db  *sqlitestore.Store
	now time.Time
}

// openTestDB opens a fresh sqlite DB rooted in t.TempDir() and registers a
// cleanup to close it. The returned handle is suitable for daemon.Config.
func openTestDB(t *testing.T) testDBHandle {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return testDBHandle{db: d, now: time.Now().UTC()}
}

// startDefaultTestServer opens a fresh test DB and starts an httptest.Server
// against it with the default Config. Returns the server and the DB
// handle so tests can inspect or mutate state below the HTTP layer.
func startDefaultTestServer(t *testing.T) (*httptest.Server, testDBHandle) {
	t.Helper()
	d := openTestDB(t)
	return daemontest.StartTestServer(t, httpd.Config{DB: d.db, StartedAt: d.now}), d
}

// newServerWithGitWorkspace creates a fresh git repo in t.TempDir(), wires a
// daemon server against a fresh DB, and returns a handle exposing both. When
// originURL is non-empty it is added as the "origin" remote so alias
// derivation has an http(s) URL to chew on. Optional serverOptions tweak the
// Config before the http server starts (e.g. installing a hooks sink).
func newServerWithGitWorkspace(t *testing.T, originURL string, opts ...serverOption) *httptestServerHandle {
	t.Helper()
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	if originURL != "" {
		testfix.RunGit(t, dir, "remote", "add", "origin", originURL)
	}
	d := openTestDB(t)
	cfg := httpd.Config{DB: d.db, StartedAt: d.now}
	for _, opt := range opts {
		opt(&cfg)
	}
	ts := daemontest.StartTestServer(t, cfg)
	return &httptestServerHandle{ts: ts, dir: dir, db: d.db}
}

func newServerWithLocalWorkspace(
	t *testing.T, projectName string, opts ...serverOption,
) (*httptestServerHandle, int64) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, projectName))
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), projectName)
	require.NoError(t, err)
	_, err = d.db.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	cfg := httpd.Config{DB: d.db, StartedAt: d.now}
	for _, opt := range opts {
		opt(&cfg)
	}
	ts := daemontest.StartTestServer(t, cfg)
	return &httptestServerHandle{ts: ts, dir: dir, db: d.db}, project.ID
}

// resolveProjectID posts /api/v1/projects/resolve for the given workspace dir
// and returns the resolved project rowid. Saves callers from declaring an
// anonymous struct just to extract the ID.
func resolveProjectID(t *testing.T, ts *httptest.Server, dir string) int64 {
	t.Helper()
	_, bs := daemontest.PostJSON(t, ts, "/api/v1/projects/resolve", map[string]any{"start_path": dir})
	var rbody struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(bs, &rbody), string(bs))
	return rbody.Project.ID
}

// newTestServer is a thin convenience wrapper over startDefaultTestServer for
// tests that don't need access to the underlying *sqlitestore.Store.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts, _ := startDefaultTestServer(t)
	return ts
}

// patchJSON issues a PATCH request with a JSON body and returns the response
// plus the buffered body. Mirrors postJSON for the PATCH-only handlers.
func patchJSON(t *testing.T, ts *httptest.Server, path string, body any) (*http.Response, []byte) {
	t.Helper()
	js, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, ts.URL+path, bytes.NewReader(js))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, _ := io.ReadAll(resp.Body)
	return resp, bs
}

// doReq builds and executes an arbitrary-method HTTP request against ts. When
// body is non-nil it is JSON-encoded and Content-Type is set automatically;
// extra headers are layered on top. The response body is fully drained and
// returned, and resp.Body is closed before the function returns.
func doReq(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		js, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(js)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, bodyReader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, bs
}

// archiveProject soft-deletes (archives) a project via the DB layer. Pass
// force=true to bypass the open-issues guard when the project still has live
// issues. Tests use this to set up the archived-project state without going
// through the HTTP DELETE path.
func archiveProject(t *testing.T, h *httptestServerHandle, projectID int64, force bool) {
	t.Helper()
	_, _, err := h.DB().RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: projectID,
		Actor:     "tester",
		Force:     force,
	})
	require.NoError(t, err)
}

// getAndUnmarshal performs a GET against ts, asserts the response status
// matches wantStatus, and decodes the body into target. The raw body is
// surfaced in failure messages so debugging doesn't require rerunning.
func getAndUnmarshal(t *testing.T, ts *httptest.Server, path string, wantStatus int, target any) {
	t.Helper()
	resp, bs := getStatusBody(t, ts, path)
	require.Equalf(t, wantStatus, resp.StatusCode, "GET %s: status %d, body: %s", path, resp.StatusCode, string(bs))
	require.NoError(t, json.Unmarshal(bs, target), string(bs))
}

// getStatusBody is like getBody but returns the response so callers can assert
// on non-2xx status codes.
func getStatusBody(t *testing.T, ts *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
	require.NoError(t, err)
	resp, err := ts.Client().Do(req) //nolint:gosec // G704: test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, bs
}

// httpResp is a status+body pair captured by postWithHeader. The bytes are
// already drained, so callers can read the body multiple times.
type httpResp struct {
	status int
	body   []byte
}

// postWithHeader is like postJSON but allows setting custom headers (e.g. the
// Idempotency-Key header tested by the createIssue handler).
func postWithHeader(t *testing.T, ts *httptest.Server, path string, headers map[string]string, body any) httpResp {
	t.Helper()
	bs, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		ts.URL+path, bytes.NewReader(bs))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req) //nolint:gosec // G704: test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return httpResp{status: resp.StatusCode, body: out}
}

// requireOK asserts that the captured response was a 200 OK; surfaces the body
// in the failure message so callers don't need to repeat the wrap.
func requireOK(t *testing.T, r httpResp) {
	t.Helper()
	require.Equalf(t, 200, r.status, "expected 200, got %d: %s", r.status, string(r.body))
}

// assertNoReceive asserts that no StreamMsg arrives on ch within the timeout.
// A delivery is reported via t.Fatalf, surfacing the offending message.
func assertNoReceive(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: unexpected delivery %+v", label, got)
	case <-time.After(timeout):
	}
}

// assertChannelClosed waits up to timeout for ch to be closed, draining any
// values delivered in the meantime. Any value received before the close is
// discarded — callers that care about delivered values should drain explicitly.
func assertChannelClosed(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-time.After(remaining):
		}
	}
	stacktest.Dump(t)
	t.Fatalf("%s: channel was not closed within %s", label, timeout)
}

// broadcastEvent constructs a synthetic issue.created event with the given
// IDs and broadcasts it through b.
func broadcastEvent(b *httpd.EventBroadcaster, projectID, eventID int64) {
	b.Broadcast(httpd.NewEventMsg(projectID, db.Event{
		ID: eventID, ProjectID: projectID, Type: "issue.created",
	}))
}

// doReqEnv is the workhorse for testenv-based HTTP helpers. It sets the
// auth bearer (the testenv default token), Content-Type when a body is
// present, and an If-Match header when ifMatch is non-empty.
func doReqEnv(t *testing.T, env *testenv.Env, method, url, body, ifMatch string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, r)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer tok")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	return resp
}

func doGet(t *testing.T, env *testenv.Env, url string) *http.Response {
	return doReqEnv(t, env, http.MethodGet, url, "", "")
}

func doPost(t *testing.T, env *testenv.Env, url, body string) *http.Response {
	return doReqEnv(t, env, http.MethodPost, url, body, "")
}

func doPostWithIfMatch(t *testing.T, env *testenv.Env, url, body, ifMatch string) *http.Response {
	return doReqEnv(t, env, http.MethodPost, url, body, ifMatch)
}

func doPatch(t *testing.T, env *testenv.Env, url, body, ifMatch string) *http.Response {
	return doReqEnv(t, env, http.MethodPatch, url, body, ifMatch)
}

func doDeleteWithIfMatch(t *testing.T, env *testenv.Env, url, ifMatch string) *http.Response {
	return doReqEnv(t, env, http.MethodDelete, url, "", ifMatch)
}

// readClose drains and closes resp.Body, returning the bytes. Use it in tests
// that fire several requests in sequence so each body is closed eagerly rather
// than accumulating deferred closes until the function returns.
func readClose(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return bs
}

func TestBootstrapProjectUsesFastLocalBinding(t *testing.T) {
	h, projectID := bootstrapProject(t)
	require.NotZero(t, projectID)
	require.NoDirExists(t, filepath.Join(h.dir, ".git"))

	aliases, err := h.DB().ProjectAliases(t.Context(), projectID)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	require.Equal(t, "local", aliases[0].AliasKind)
}
