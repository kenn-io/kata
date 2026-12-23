package daemon_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronUsageDisabled(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	service, err := agentsview.NewService(config.ResolvedAgentsView{}, false)
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, AgentsView: service})
	defer func() { _ = server.Close() }()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/usage", project.ID, cronHTTPUID(t)), nil)
	out := httptest.NewRecorder()
	server.Handler().ServeHTTP(out, req)
	require.Equal(t, http.StatusServiceUnavailable, out.Code, out.Body.String())
	require.Contains(t, out.Body.String(), "usage_source_disabled")
	require.Contains(t, out.Header().Get("Cache-Control"), "no-store")
}

func TestDoctorAgentsViewSource(t *testing.T) {
	env := testenv.New(t)
	var calls, version atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = fmt.Fprintf(w, `{"api_version":%d}`, version.Load())
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"session_not_found","message":"not found"}}`))
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		name, url, want string
		version         int32
		calls           int32
	}{
		{"off", "", `{"state":"off"}`, 0, 0},
		{"on", upstream.URL, `{"state":"ok"}`, 15, 1},
		{"newer", upstream.URL, `{"state":"ok"}`, 69, 1},
		{"older", upstream.URL, `{"state":"unsupported_version","api_version":12}`, 12, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version.Store(tc.version)
			calls.Store(0)
			service, err := agentsview.NewService(config.ResolvedAgentsView{URL: tc.url, BrowserURL: tc.url}, false)
			require.NoError(t, err)
			server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, AgentsView: service})
			t.Cleanup(func() { _ = server.Close() })
			out := httptest.NewRecorder()
			server.Handler().ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/doctor", nil))
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			require.Contains(t, out.Body.String(), `"agentsview":`+tc.want)
			require.Equal(t, tc.calls, calls.Load())
		})
	}
}

func TestCronUsageAnonymousDoesNotContactEnabledSource(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(upstream.Close)
	service, err := agentsview.NewService(config.ResolvedAgentsView{URL: upstream.URL, BrowserURL: upstream.URL}, false)
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, InsecureReadonly: true, AgentsView: service})
	defer func() { _ = server.Close() }()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/usage", project.ID, cronHTTPUID(t)), nil)
	out := httptest.NewRecorder()
	server.Handler().ServeHTTP(out, req)
	require.Equal(t, http.StatusForbidden, out.Code, out.Body.String())
	require.Contains(t, out.Body.String(), "usage_forbidden")
	require.Zero(t, calls.Load())
}

func TestCronCapabilitiesAdvertiseUsageSource(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	enabled, err := agentsview.NewService(config.ResolvedAgentsView{URL: "https://agentsview.example", BrowserURL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	disabled, err := agentsview.NewService(config.ResolvedAgentsView{}, false)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, source string
		service      *agentsview.Service
	}{{"off", "none", disabled}, {"on", "agentsview", enabled}} {
		t.Run(tc.name, func(t *testing.T) {
			server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, AgentsView: tc.service})
			t.Cleanup(func() { _ = server.Close() })
			request := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
			out := httptest.NewRecorder()
			server.Handler().ServeHTTP(out, request)
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			require.Contains(t, out.Body.String(), `"source":"`+tc.source+`"`)
		})
	}
}

func TestCronUsageHTTPErrors(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Example", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Example"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Example"}, Overlap: "allow", Catchup: "skip"}})
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "pi", SessionID: "one"}, {Agent: "pi", SessionID: "two"}}
	uid := cronHTTPUID(t)
	_, err = env.DB.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: uid, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1, Sessions: &sessions}})
	require.NoError(t, err)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"api_version":15}`))
			return
		}
		id := "one"
		if strings.Contains(r.URL.Path, "/two/") {
			id = "two"
		}
		_, _ = fmt.Fprintf(w, `{"agent":"pi","session_id":%q,"has_cost":true,"has_token_data":true,"cost":{"microdollars":9223372036854775807},"cost_source":"reported"}`, id)
	}))
	t.Cleanup(upstream.Close)
	enabled, err := agentsview.NewService(config.ResolvedAgentsView{URL: upstream.URL, BrowserURL: upstream.URL}, false)
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, AgentsView: enabled})
	t.Cleanup(func() { _ = server.Close() })
	for _, tc := range []struct {
		uid    string
		status int
		code   string
	}{{uid, http.StatusBadGateway, "usage_total_overflow"}, {cronHTTPUID(t), http.StatusNotFound, ""}} {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/usage", project.ID, tc.uid), nil)
		out := httptest.NewRecorder()
		server.Handler().ServeHTTP(out, request)
		require.Equal(t, tc.status, out.Code, out.Body.String())
		if tc.code != "" {
			require.Contains(t, out.Body.String(), tc.code)
		}
	}
}
