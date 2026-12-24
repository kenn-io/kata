package storetest

import (
	"context"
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
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronUsageReadDoesNotChangeRunOrEvents(t *testing.T) {
	env := testenv.New(t)
	assertCronUsageReadDoesNotChangeRunOrEvents(t.Context(), t, env.DB)
}

func assertCronUsageReadDoesNotChangeRunOrEvents(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Example", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Example"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Example"}, Overlap: "allow", Catchup: "skip"}})
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "pi", SessionID: "session"}}
	uid := daemontest.CronHTTPUID(t)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: uid, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1, Sessions: &sessions}})
	require.NoError(t, err)
	otherSessions := []cron.Session{{Agent: "pi", SessionID: "other-session"}}
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1, Sessions: &otherSessions}})
	require.NoError(t, err)
	before, err := store.CronRun(ctx, project.ID, uid)
	require.NoError(t, err)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok)
	cursor, err := uiStore.UIEventCursor(ctx)
	require.NoError(t, err)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = w.Write([]byte(`{"api_version":15}`))
			return
		}
		calls.Add(1)
		if r.URL.Path != "/api/v1/sessions/session/usage" {
			t.Errorf("unexpected lookup: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"agent":"pi","session_id":"session","has_cost":true,"has_token_data":true,"cost":{"microdollars":0},"cost_source":"reported"}`))
	}))
	t.Cleanup(upstream.Close)
	svc, err := agentsview.NewService(config.ResolvedAgentsView{URL: upstream.URL, BrowserURL: upstream.URL}, false)
	require.NoError(t, err)
	server := daemon.NewServer(httpd.Config{DB: store, AgentsView: svc})
	t.Cleanup(func() { _ = server.Close() })
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s/usage", project.ID, strings.ToLower(uid)), nil)
	out := httptest.NewRecorder()
	server.Handler().ServeHTTP(out, req)
	require.Equal(t, http.StatusOK, out.Code, out.Body.String())
	require.Contains(t, out.Body.String(), `"state":"complete"`)
	require.Contains(t, out.Body.String(), `"run_uid":"`+before.UID+`"`)
	require.Contains(t, out.Body.String(), `"cost_microdollars":0`)
	require.Contains(t, out.Header().Get("Cache-Control"), "no-store")
	require.EqualValues(t, 1, calls.Load())
	after, err := store.CronRun(ctx, project.ID, uid)
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterCursor, err := uiStore.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, cursor, afterCursor)
	again := httptest.NewRecorder()
	server.Handler().ServeHTTP(again, httptest.NewRequestWithContext(ctx, http.MethodGet, req.URL.String(), nil))
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	require.EqualValues(t, 2, calls.Load())
}
