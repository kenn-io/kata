package daemontest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// IssuesURL returns the issues collection URL for the given project rowid.
func IssuesURL(projectID int64) string {
	return fmt.Sprintf("/api/v1/projects/%d/issues", projectID)
}

// IssueURLRef builds the per-issue URL from a string ref. Use this for new
// tests that hold a short_id or UID directly.
func IssueURLRef(projectID int64, ref, suffix string) string {
	if suffix == "" {
		return fmt.Sprintf("/api/v1/projects/%d/issues/%s", projectID, ref)
	}
	return fmt.Sprintf("/api/v1/projects/%d/issues/%s/%s", projectID, ref, suffix)
}

// AssertAPIError asserts the response carries the standard error envelope
// shape with the given HTTP status and error.code. The raw body is surfaced
// in failure messages so debugging doesn't require rerunning with -v.
func AssertAPIError(t *testing.T, status int, body []byte, wantStatus int, wantCode string) api.ErrorEnvelope {
	t.Helper()
	require.Equalf(t, wantStatus, status, "status: got %d, body: %s", status, string(body))
	var envelope api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(body, &envelope), string(body))
	assert.Equal(t, wantCode, envelope.Error.Code, string(body))
	return envelope
}

// StartTestServer wires a daemon server with the given config, mounts it on
// an httptest.Server, and registers cleanups for both. Tests that need a
// custom ServerConfig (read-only DB, hooks sink, etc.) use this directly;
// callers that just need a default server should use startDefaultTestServer.
func StartTestServer(t *testing.T, cfg httpd.Config) *httptest.Server {
	t.Helper()
	srv := daemon.NewServer(cfg)
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// PostJSON issues a POST with a JSON body and returns the response plus the
// fully-drained body. The shared default for POST tests in this package.
func PostJSON(t interface {
	require.TestingT
	Helper()
	Context() context.Context
}, ts *httptest.Server, path string, body any) (*http.Response, []byte) {
	t.Helper()
	js, err := json.Marshal(body)
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+path, bytes.NewReader(js))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, _ := io.ReadAll(resp.Body)
	return resp, bs
}

// GetBody runs a GET against the test server and asserts a 2xx status. It returns
// the body as a string for easy substring assertions.
func GetBody(t *testing.T, ts *httptest.Server, path string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
	require.NoError(t, err)
	resp, err := ts.Client().Do(req) //nolint:gosec // G704: test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	return string(bs)
}

// ReceiveMsg blocks until a StreamMsg arrives on ch or timeout fires; on
// timeout it calls t.Fatalf with the supplied label so failures identify the
// site without a custom select block.
func ReceiveMsg(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) httpd.StreamMsg {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(timeout):
		stacktest.Dump(t)
		t.Fatalf("%s: did not receive within %s", label, timeout)
		return httpd.StreamMsg{}
	}
}

// SeedProject creates a project named name via the DB and asserts no error.
// Lives here instead of per-file so handler tests in different domains share
// the same fixture.
func SeedProject(t *testing.T, env *testenv.Env, name string) db.Project {
	t.Helper()
	p, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	return p
}

// EnvDoRaw is the raw-body counterpart to envDoJSON. It builds an arbitrary
// request (optional JSON body, optional headers), executes it, and returns the
// response paired with the buffered body bytes. Use this when the test needs
// to assert on the raw payload (substring checks, error envelopes) instead of
// decoding into a typed struct. resp.Body is closed before return.
func EnvDoRaw(t *testing.T, env *testenv.Env, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		js, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(js)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, env.URL+path, bodyReader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := env.HTTP.Do(req) //nolint:gosec // test request to loopback URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, bs
}

// ProjectPath returns the URL prefix for resources scoped to a project rowid.
func ProjectPath(projectID int64) string {
	return "/api/v1/projects/" + strconv.FormatInt(projectID, 10)
}

// IssuePathRef builds the issue resource URL from a string ref. Use this
// from tests that hold the issue's short_id or UID directly.
func IssuePathRef(projectID int64, ref, suffix string) string {
	base := ProjectPath(projectID) + "/issues/" + ref
	if suffix == "" {
		return base
	}
	return base + "/" + suffix
}

// RevETag returns the ETag for an issue revision.
func RevETag(rev int64) string {
	return fmt.Sprintf(`"rev-%d"`, rev)
}

// IssueRoute returns the URL path of an issue, with an optional suffix.
func IssueRoute(projectID int64, ref, suffix string) string {
	if suffix == "" {
		return fmt.Sprintf("/api/v1/projects/%d/issues/%s", projectID, ref)
	}
	return fmt.Sprintf("/api/v1/projects/%d/issues/%s/%s", projectID, ref, suffix)
}

// DoRawWithExplicitHeader sends a request and sends empty header values too.
func DoRawWithExplicitHeader(
	t *testing.T,
	baseURL, method, path string,
	body any,
	headers map[string]string,
) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		// Use direct map assignment so an empty string value is actually sent
		// as a present-but-empty HTTP header rather than being omitted.
		req.Header[http.CanonicalHeaderKey(k)] = []string{v}
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // httptest URL is test-controlled
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, raw
}

// ReadIssueRevision returns the stored issue.
func ReadIssueRevision(t *testing.T, store db.Storage, issueID int64) db.Issue {
	t.Helper()
	iss, err := store.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	return iss
}

// ScopedProjectPath returns the URL path of suffix under a project.
func ScopedProjectPath(projectID int64, suffix string) string {
	return "/api/v1/projects/" + strconv.FormatInt(projectID, 10) + "/" + suffix
}
