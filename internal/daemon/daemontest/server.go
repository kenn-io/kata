package daemontest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

// HttptestServerHandle bundles a httptest.Server with the on-disk workspace
// directory the server was bootstrapped against. The ts field is typed as
// any to keep cross-helper imports loose; tests cast to *httptest.Server.
type HttptestServerHandle struct {
	Ts  any // *httptest.Server, but kept generic to avoid import cycles in helpers
	Dir string
	db  *sqlitestore.Store
}

// DB returns the *sqlitestore.Store the test server is wired against, so a test can
// reach below the HTTP surface to set up state (e.g. soft-delete an issue
// before retrying create-with-idempotency-key).
func (h *HttptestServerHandle) DB() *sqlitestore.Store { return h.db }

// ServerOption mutates a httpd.Config before the test server starts.
// Used by helpers that wire a fresh server (e.g. NewServerWithGitWorkspace,
// BootstrapProject) so callers can install non-default plumbing such as a
// recording hooks sink without having to duplicate the bootstrap dance.
type ServerOption func(*httpd.Config)

// WithHooksSink installs sink as the daemon's hooks.Sink so tests can observe
// every Enqueue call without spinning up the real dispatcher.
func WithHooksSink(sink hooks.Sink) ServerOption {
	return func(c *httpd.Config) { c.Hooks = sink }
}

// WithBroadcaster installs b as the daemon's EventBroadcaster so tests can
// subscribe before invoking handlers that should broadcast mutation events.
func WithBroadcaster(b *httpd.EventBroadcaster) ServerOption {
	return func(c *httpd.Config) { c.Broadcaster = b }
}

// IssueURL returns the URL for a specific issue under a project. The int64
// parameter is the issue's row id (e.g. from BootstrapProjectWithIssue);
// the helper resolves it to the issue's short_id via the active
// handle set by BootstrapProjectWithIssue. Tests that bootstrap on their
// own should call issueURLRef directly. Falls back to formatting the
// id as a string when no handle is registered (preserves negative-path
// tests like "/issues/9999" that intentionally point at no row).
func IssueURL(projectID int64, issueID int64, suffix string) string {
	ref := fmt.Sprintf("%d", issueID)
	if currentHandleForIssueURL != nil {
		issue, err := currentHandleForIssueURL.DB().IssueByID(context.Background(), issueID)
		if err == nil && issue.ShortID != "" {
			ref = issue.ShortID
		}
	}
	return IssueURLRef(projectID, ref, suffix)
}

// IssueRefByID returns the short_id of an issue by its row id. Helper for
// tests that need to call the surface API with a wire-format ref.
func IssueRefByID(t *testing.T, h *HttptestServerHandle, issueID int64) string {
	t.Helper()
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	return issue.ShortID
}

// LinkPeerTest mirrors api.LinkPeer for test JSON decoding. UID is the
// canonical reference; ShortID is the rendered display value.
type LinkPeerTest struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Project     string `json:"project"`
	QualifiedID string `json:"qualified_id"`
	Status      string `json:"status"`
}

// IssueShortIDFromCreate decodes the short_id field from a /issues POST
// response. Tests use this to capture the newly-minted short_id and feed it
// back as a ref to subsequent links_delta / link API calls.
func IssueShortIDFromCreate(t *testing.T, bs []byte) string {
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

// BootstrapProject spins up a fresh server with a local workspace binding,
// returning the handle and the project rowid. Used as a shared setup for
// handler tests that need a project, not the project-init path itself. Tests
// for git/init behavior should use NewServerWithGitWorkspace directly.
func BootstrapProject(t *testing.T, opts ...ServerOption) (*HttptestServerHandle, int64) {
	t.Helper()
	h, projectID := NewServerWithLocalWorkspace(t, "kata", opts...)
	// Register the handle so IssueURL can look up issue.short_id at request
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

// BootstrapProjectWithIssue runs BootstrapProject and additionally posts a
// minimal issue. Returns the handle, the cast *httptest.Server, the
// project rowid, and the seeded issue's row id. The fourth return value
// is treated as the issue ref in tests via IssueURL — the helper looks up
// the row's short_id and substitutes it into the URL.
func BootstrapProjectWithIssue(t *testing.T) (*HttptestServerHandle, *httptest.Server, int64, int64) {
	t.Helper()
	h, pid := BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	resp, bs := PostJSON(t, ts, IssuesURL(pid),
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

// currentHandleForIssueURL is set by BootstrapProjectWithIssue so IssueURL
// can look up an int64 issue id → short_id at request time. Tests run
// sequentially within a package by default; t.Cleanup wipes the pointer
// after each test so the global never leaks between tests.
var currentHandleForIssueURL *HttptestServerHandle

// TestDBHandle bundles a fresh *sqlitestore.Store and a started-at timestamp for daemon
// server tests.
type TestDBHandle struct {
	Db  *sqlitestore.Store
	Now time.Time
}

// OpenTestDB opens a fresh sqlite DB rooted in t.TempDir() and registers a
// cleanup to close it. The returned handle is suitable for httpd.Config.
func OpenTestDB(t *testing.T) TestDBHandle {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return TestDBHandle{Db: d, Now: time.Now().UTC()}
}

// StartDefaultTestServer opens a fresh test DB and starts an httptest.Server
// against it with the default Config. Returns the server and the DB
// handle so tests can inspect or mutate state below the HTTP layer.
func StartDefaultTestServer(t *testing.T) (*httptest.Server, TestDBHandle) {
	t.Helper()
	d := OpenTestDB(t)
	return StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now}), d
}

// NewServerWithGitWorkspace creates a fresh git repo in t.TempDir(), wires a
// daemon server against a fresh DB, and returns a handle exposing both. When
// originURL is non-empty it is added as the "origin" remote so alias
// derivation has an http(s) URL to chew on. Optional serverOptions tweak the
// Config before the http server starts (e.g. installing a hooks sink).
func NewServerWithGitWorkspace(t *testing.T, originURL string, opts ...ServerOption) *HttptestServerHandle {
	t.Helper()
	dir := t.TempDir()
	testfix.RunGit(t, dir, "init", "--quiet")
	if originURL != "" {
		testfix.RunGit(t, dir, "remote", "add", "origin", originURL)
	}
	d := OpenTestDB(t)
	cfg := httpd.Config{DB: d.Db, StartedAt: d.Now}
	for _, opt := range opts {
		opt(&cfg)
	}
	ts := StartTestServer(t, cfg)
	return &HttptestServerHandle{Ts: ts, Dir: dir, db: d.Db}
}

// NewServerWithLocalWorkspace starts a server with one project, bound to a new
// folder by its .kata.toml and a local alias.
func NewServerWithLocalWorkspace(
	t *testing.T, projectName string, opts ...ServerOption,
) (*HttptestServerHandle, int64) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, projectName))
	d := OpenTestDB(t)
	project, err := d.Db.CreateProject(t.Context(), projectName)
	require.NoError(t, err)
	_, err = d.Db.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	cfg := httpd.Config{DB: d.Db, StartedAt: d.Now}
	for _, opt := range opts {
		opt(&cfg)
	}
	ts := StartTestServer(t, cfg)
	return &HttptestServerHandle{Ts: ts, Dir: dir, db: d.Db}, project.ID
}

// NewTestServer is a thin convenience wrapper over StartDefaultTestServer for
// tests that don't need access to the underlying *sqlitestore.Store.
func NewTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts, _ := StartDefaultTestServer(t)
	return ts
}

// PatchJSON issues a PATCH request with a JSON body and returns the response
// plus the buffered body. Mirrors postJSON for the PATCH-only handlers.
func PatchJSON(t *testing.T, ts *httptest.Server, path string, body any) (*http.Response, []byte) {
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

// ArchiveProject soft-deletes (archives) a project via the DB layer. Pass
// force=true to bypass the open-issues guard when the project still has live
// issues. Tests use this to set up the archived-project state without going
// through the HTTP DELETE path.
func ArchiveProject(t *testing.T, h *HttptestServerHandle, projectID int64, force bool) {
	t.Helper()
	_, _, err := h.DB().RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: projectID,
		Actor:     "tester",
		Force:     force,
	})
	require.NoError(t, err)
}

// GetAndUnmarshal performs a GET against ts, asserts the response status
// matches wantStatus, and decodes the body into target. The raw body is
// surfaced in failure messages so debugging doesn't require rerunning.
func GetAndUnmarshal(t *testing.T, ts *httptest.Server, path string, wantStatus int, target any) {
	t.Helper()
	resp, bs := GetStatusBody(t, ts, path)
	require.Equalf(t, wantStatus, resp.StatusCode, "GET %s: status %d, body: %s", path, resp.StatusCode, string(bs))
	require.NoError(t, json.Unmarshal(bs, target), string(bs))
}

// GetStatusBody is like getBody but returns the response so callers can assert
// on non-2xx status codes.
func GetStatusBody(t *testing.T, ts *httptest.Server, path string) (*http.Response, []byte) {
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

// HTTPResp is a status+body pair captured by PostWithHeader. The bytes are
// already drained, so callers can read the body multiple times.
type HTTPResp struct {
	Status int
	Body   []byte
}

// PostWithHeader is like postJSON but allows setting custom headers (e.g. the
// Idempotency-Key header tested by the createIssue handler).
func PostWithHeader(t *testing.T, ts *httptest.Server, path string, headers map[string]string, body any) HTTPResp {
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
	return HTTPResp{Status: resp.StatusCode, Body: out}
}

// RequireOK asserts that the captured response was a 200 OK; surfaces the body
// in the failure message so callers don't need to repeat the wrap.
func RequireOK(t *testing.T, r HTTPResp) {
	t.Helper()
	require.Equalf(t, 200, r.Status, "expected 200, got %d: %s", r.Status, string(r.Body))
}

// DoReqEnv is the workhorse for testenv-based HTTP helpers. It sets the
// auth bearer (the testenv default token), Content-Type when a body is
// present, and an If-Match header when ifMatch is non-empty.
func DoReqEnv(t *testing.T, env *testenv.Env, method, url, body, ifMatch string) *http.Response {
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

// DoGet sends a GET request.
func DoGet(t *testing.T, env *testenv.Env, url string) *http.Response {
	return DoReqEnv(t, env, http.MethodGet, url, "", "")
}

// DoPost sends a POST request.
func DoPost(t *testing.T, env *testenv.Env, url, body string) *http.Response {
	return DoReqEnv(t, env, http.MethodPost, url, body, "")
}

// DoPostWithIfMatch sends a POST request with an If-Match header.
func DoPostWithIfMatch(t *testing.T, env *testenv.Env, url, body, ifMatch string) *http.Response {
	return DoReqEnv(t, env, http.MethodPost, url, body, ifMatch)
}

// DoPatch sends a PATCH request with an If-Match header.
func DoPatch(t *testing.T, env *testenv.Env, url, body, ifMatch string) *http.Response {
	return DoReqEnv(t, env, http.MethodPatch, url, body, ifMatch)
}

// DoDeleteWithIfMatch sends a DELETE request with an If-Match header.
func DoDeleteWithIfMatch(t *testing.T, env *testenv.Env, url, ifMatch string) *http.Response {
	return DoReqEnv(t, env, http.MethodDelete, url, "", ifMatch)
}

// ReadClose drains and closes resp.Body, returning the bytes. Use it in tests
// that fire several requests in sequence so each body is closed eagerly rather
// than accumulating deferred closes until the function returns.
func ReadClose(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return bs
}
