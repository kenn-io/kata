package daemon_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
)

func TestServer_PingReturnsOK(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	resp, body := daemontest.GetStatusBody(t, ts, "/api/v1/ping")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), `"ok":true`)
}

func TestServer_ExposesStandardPprofHandlers(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	for _, tc := range []struct {
		path               string
		wantContentType    string
		wantDisposition    string
		wantBodySubstring  string
		cancelBeforeHandle bool
	}{
		{
			path:              "/debug/pprof/",
			wantContentType:   "text/html; charset=utf-8",
			wantBodySubstring: "Types of profiles available:",
		},
		{
			path:            "/debug/pprof/heap",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename="heap"`,
		},
		{
			path:              "/debug/pprof/cmdline",
			wantContentType:   "text/plain; charset=utf-8",
			wantBodySubstring: "daemon.test",
		},
		{
			path:              "/debug/pprof/symbol",
			wantContentType:   "text/plain; charset=utf-8",
			wantBodySubstring: "num_symbols:",
		},
		{
			path:               "/debug/pprof/profile?seconds=1",
			wantContentType:    "application/octet-stream",
			wantDisposition:    `attachment; filename="profile"`,
			cancelBeforeHandle: true,
		},
		{
			path:               "/debug/pprof/trace?seconds=1",
			wantContentType:    "application/octet-stream",
			wantDisposition:    `attachment; filename="trace"`,
			cancelBeforeHandle: true,
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			req.RemoteAddr = "127.0.0.1:12345"
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, ts.Listener.Addr().(*net.TCPAddr)))
			if tc.cancelBeforeHandle {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			recorder := httptest.NewRecorder()

			ts.Config.Handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			defer func() { _ = resp.Body.Close() }()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.wantContentType, resp.Header.Get("Content-Type"))
			assert.Equal(t, tc.wantDisposition, resp.Header.Get("Content-Disposition"))
			if tc.wantBodySubstring != "" {
				assert.Contains(t, recorder.Body.String(), tc.wantBodySubstring)
			}
		})
	}
}

func TestServer_RejectsNonEmptyOrigin(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	resp, _ := daemontest.DoReq(t, ts, http.MethodGet, "/api/v1/ping", nil, map[string]string{
		"Origin": "https://attacker.example.com",
	})
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

func TestServer_MutationRequiresJSON(t *testing.T) {
	ts, _ := daemontest.StartDefaultTestServer(t)

	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/projects/resolve", strings.NewReader(`{"start_path":"/x"}`))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
}

func TestAttributedWriteDoesNotApplyFederationTokenActorPolicy(t *testing.T) {
	resp := createIssueWithActor(t, "bootstrap")
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func createIssueWithActor(t *testing.T, actor string) *http.Response {
	t.Helper()
	ts, handle := daemontest.StartDefaultTestServer(t)
	project, err := handle.Db.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	resp, _ := daemontest.DoReq(t, ts, http.MethodPost, daemontest.IssuesURL(project.ID), map[string]any{
		"actor": actor,
		"title": "example issue",
	}, nil)
	return resp
}

// TestResetCounterEndpointReturns404 pins that the /reset-counter endpoint
// is gone after the short_id cutover (spec §9.5). With next_issue_number
// dropped from the schema there is no counter to reset.
func TestResetCounterEndpointReturns404(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)
	pidStr := strconv.FormatInt(pid, 10)
	resp, _ := daemontest.PostJSON(t, ts, "/api/v1/projects/"+pidStr+"/reset-counter",
		map[string]any{"to": 1})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}
