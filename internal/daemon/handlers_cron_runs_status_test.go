package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronRunListStatusFilter(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{
		ProjectID: project.ID, Name: "Review", Actor: "worker",
		Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "allow", Catchup: "skip"},
	})
	require.NoError(t, err)
	runs := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
	ended := time.Now().UTC().Format(time.RFC3339Nano)
	skipped := map[string]bool{}
	for i := range 4 {
		id := cronHTTPUID(t)
		body := map[string]any{"actor": "worker", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "running", "summary": map[string]any{"version": 1}, "expected_revision": 0}
		if i%2 == 0 {
			body["status"], body["ended_at"] = "skipped", ended
			body["summary"] = map[string]any{"version": 1, "message": "reason: overlap\nprevious run active"}
			skipped[id] = true
		} else {
			body["started_at"] = ended
		}
		status, raw := cronHTTP(t, env, http.MethodPut, fmt.Sprintf("%s/%s", runs, id), body)
		require.Equalf(t, http.StatusOK, status, "%s", raw)
	}
	listed := func(query string) (int, []string, string) {
		status, raw := cronHTTP(t, env, http.MethodGet, runs+query, nil)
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
			if query != "" {
				require.NotEqual(t, "running", run.Status)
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
}
