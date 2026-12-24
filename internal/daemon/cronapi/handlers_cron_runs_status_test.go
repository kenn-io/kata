package cronapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronRunListStatusFilter(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{
		ProjectID: project.ID, Name: "Review", Actor: "worker",
		Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "allow", Catchup: "skip"},
	})
	require.NoError(t, err)
	runs := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
	ended := time.Now().UTC().Format(time.RFC3339Nano)
	skipped := map[string]bool{}
	for i := range 4 {
		id := daemontest.CronHTTPUID(t)
		body := map[string]any{"actor": "worker", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "running", "summary": map[string]any{"version": 1}, "expected_revision": 0}
		if i%2 == 0 {
			body["status"], body["ended_at"] = "skipped", ended
			body["summary"] = map[string]any{"version": 1, "message": "reason: overlap\nprevious run active"}
			skipped[id] = true
		} else {
			body["started_at"] = ended
		}
		status, raw := daemontest.CronHTTP(t, env, http.MethodPut, fmt.Sprintf("%s/%s", runs, id), body)
		require.Equalf(t, http.StatusOK, status, "%s", raw)
	}
	listed := func(query string) (int, []string, string) {
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, runs+query, nil)
		var page struct {
			Runs []struct {
				UID    string `json:"uid"`
				Status string `json:"status"`
			} `json:"runs"`
			Next string `json:"next_before_uid"`
		}
		if status == http.StatusOK {
			require.NoError(t, json.Unmarshal(raw, &page))
		}
		ids := []string{}
		for _, run := range page.Runs {
			if query == "?status=skipped" || strings.HasPrefix(query, "?status=skipped&limit") {
				require.Equal(t, "skipped", run.Status)
			}
			ids = append(ids, run.UID)
		}
		return status, ids, page.Next
	}

	status, ids, _ := listed("")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, ids, 4)

	status, ids, _ = listed("?status=skipped")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, ids, 2)
	for _, id := range ids {
		require.True(t, skipped[id])
	}

	status, first, next := listed("?status=skipped&limit=1")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, first, 1)
	require.Equal(t, first[0], next)
	status, second, _ := listed("?status=skipped&limit=1&before_uid=" + next)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, second, 1)
	require.NotEqual(t, first[0], second[0], "the cursor advances within the filtered rows")

	status, _, _ = listed("?status=bogus")
	require.Equal(t, http.StatusBadRequest, status)
	status, _, _ = listed("?status=skipped&status=bogus")
	require.Equal(t, http.StatusBadRequest, status)

	status, _, _ = listed("?status=running&status=succeeded&status=failed&status=cancelled&status=unknown&status=skipped&status=skipped")
	require.Equal(t, http.StatusBadRequest, status, "more statuses than exist are refused before the query")

	both := "?job_uid=" + job.UID + "&status=skipped&status=running"
	status, all, _ := listed("")
	require.Equal(t, http.StatusOK, status)
	status, ids, _ = listed(both)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, all, ids, "any-of statuses keep every matching run in newest-first order")
	status, ids, _ = listed(both + "&before_uid=" + all[1])
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, all[2:], ids, "the cursor applies to the combined filter")
	status, ids, _ = listed("?job_uid=" + job.UID + "&status=skipped,running")
	require.Equal(t, http.StatusBadRequest, status, "the API takes repeated parameters, not a comma list")
	require.Empty(t, ids)
	status, ids, _ = listed("?job_uid=" + daemontest.CronHTTPUID(t) + "&status=skipped&status=running")
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, ids)
}
