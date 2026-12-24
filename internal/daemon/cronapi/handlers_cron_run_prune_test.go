package cronapi_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/testenv"
)

func cronPruneHTTPFixture(t *testing.T, opts ...testenv.Option) (*testenv.Env, db.Project, string) {
	t.Helper()
	ctx := t.Context()
	env := testenv.New(t, opts...)
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	def, err := cron.ParseJob([]byte(`{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`))
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review", Actor: "operator", Definition: def})
	require.NoError(t, err)
	for i := range 3 {
		dbtest.ObserveAgedCronRun(t, env.DB, project, job, "operator", time.Now().Add(-72*time.Hour+time.Duration(i)*time.Minute).UTC())
	}
	return env, project, job.UID
}

func postCronPrune(t *testing.T, env *testenv.Env, projectID int64, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/cron/runs/actions/prune", env.URL, projectID), bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out
}

// Contract: preview is non-destructive, committed batches require exact
// confirmation, and every committed nonempty batch publishes its durable reset.
func TestCronRunPruneAPI(t *testing.T) {
	env, project, jobUID := cronPruneHTTPFixture(t)
	cutoff := time.Now().Add(-48 * time.Hour).UTC()

	// Omitted dry_run defaults to true (safe preview without confirmation).
	status, raw := postCronPrune(t, env, project.ID, map[string]any{
		"actor": "operator", "before": cutoff, "keep": 1, "limit": 1,
	}, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NotContains(t, string(raw), "reset_after_event_id")
	var preview db.CronRunPruneResult
	require.NoError(t, json.Unmarshal(raw, &preview))
	require.True(t, preview.DryRun)
	require.Equal(t, 1, preview.Pruned)
	require.Equal(t, 2, preview.Retained)
	require.True(t, preview.More)
	require.False(t, preview.ReplicasWillRebuild)
	require.Len(t, preview.Groups, 1)
	require.NotNil(t, preview.Groups[0].JobUID)
	require.Equal(t, jobUID, *preview.Groups[0].JobUID)
	require.Equal(t, 1, preview.Groups[0].Pruned)
	require.Equal(t, 2, preview.Groups[0].Retained)

	// Committed prune without confirmation fails closed.
	status, raw = postCronPrune(t, env, project.ID, map[string]any{
		"actor": "operator", "before": cutoff, "keep": 1, "dry_run": false,
	}, nil)
	require.Equal(t, http.StatusPreconditionFailed, status, string(raw))

	// Wrong confirmation fails closed.
	status, raw = postCronPrune(t, env, project.ID, map[string]any{
		"actor": "operator", "before": cutoff, "keep": 1, "dry_run": false,
	}, map[string]string{"X-Kata-Confirm": "PRUNE wrong cron runs"})
	require.Equal(t, http.StatusPreconditionFailed, status, string(raw))

	// Exact confirmation commits deletion and publishes reset to subscribers.
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()

	status, raw = postCronPrune(t, env, project.ID, map[string]any{
		"actor": "operator", "before": cutoff, "keep": 1, "dry_run": false,
	}, map[string]string{"X-Kata-Confirm": "PRUNE example-project cron runs"})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NotContains(t, string(raw), "reset_after_event_id")
	var committed db.CronRunPruneResult
	require.NoError(t, json.Unmarshal(raw, &committed))
	require.False(t, committed.DryRun)
	require.Equal(t, 2, committed.Pruned)
	require.Equal(t, 1, committed.Retained)
	require.False(t, committed.More)
	require.True(t, committed.ReplicasWillRebuild)

	select {
	case msg := <-sub.Ch:
		require.Equal(t, httpd.StreamKindEvent, msg.Kind)
		require.Equal(t, project.ID, msg.ProjectID)
		require.NotNil(t, msg.Event)
		require.Equal(t, "project.cron_runs_pruned", msg.Event.Type)
		require.Equal(t, "operator", msg.Event.Actor)
	default:
		t.Fatal("expected audit event broadcast after committed prune")
	}
	select {
	case msg := <-sub.Ch:
		require.Equal(t, httpd.StreamKindReset, msg.Kind)
		require.Equal(t, project.ID, msg.ProjectID)
		require.Positive(t, msg.ResetID)
	default:
		t.Fatal("expected reset broadcast after committed prune")
	}
}

func TestCronRunPruneInvalidBounds(t *testing.T) {
	env, project, jobUID := cronPruneHTTPFixture(t)
	recent := time.Now().Add(-2 * time.Hour).UTC()
	old := time.Now().Add(-48 * time.Hour).UTC()

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"cutoff younger than 24h", map[string]any{"actor": "operator", "before": recent, "keep": 1, "dry_run": true}},
		{"keep out of bounds", map[string]any{"actor": "operator", "before": old, "keep": 1001, "dry_run": true}},
		{"limit out of bounds", map[string]any{"actor": "operator", "before": old, "limit": 20001, "dry_run": true}},
		{"both job and workflow", map[string]any{"actor": "operator", "before": old, "job_uid": jobUID, "workflow_uid": jobUID, "dry_run": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := postCronPrune(t, env, project.ID, tc.body, nil)
			require.True(t, status == http.StatusBadRequest || status == http.StatusUnprocessableEntity, "status=%d body=%s", status, string(raw))
		})
	}
}

func TestCronRunPruneSpokeRefusal(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			env, project, _ := cronPruneHTTPFixture(t)
			_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
				HubProjectID: 1, HubProjectUID: project.UID, Actor: "operator", Enabled: enabled,
			})
			require.NoError(t, err)
			status, raw := postCronPrune(t, env, project.ID, map[string]any{
				"actor": "operator", "before": time.Now().Add(-48 * time.Hour).UTC(), "keep": 1, "dry_run": true,
			}, nil)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), `"federated_admin_required"`)
		})
	}
}
