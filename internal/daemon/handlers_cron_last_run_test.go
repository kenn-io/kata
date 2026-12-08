package daemon_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronJobLastRunAndStatusFilter(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	put := func(name string) db.CronJob {
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{
			ProjectID: project.ID, Name: name, Actor: "worker",
			Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "allow", Catchup: "skip"},
		})
		require.NoError(t, err)
		return job
	}
	failing, idle := put("Failing"), put("Idle")
	base := fmt.Sprintf("/api/v1/projects/%d/cron", project.ID)
	var latest string
	for _, status := range []string{"succeeded", "failed"} {
		latest = cronHTTPUID(t)
		body := map[string]any{"actor": "worker", "job_uid": failing.UID, "definition_event_uid": failing.DefinitionEventUID, "status": status, "summary": map[string]any{"version": 1}, "expected_revision": 0}
		code, raw := cronHTTP(t, env, http.MethodPut, base+"/runs/"+latest, body)
		require.Equalf(t, http.StatusOK, code, "%s", raw)
	}

	show := func(uid string) map[string]jsontext.Value {
		code, raw := cronHTTP(t, env, http.MethodGet, base+"/jobs/"+uid, nil)
		require.Equalf(t, http.StatusOK, code, "%s", raw)
		var body map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(raw, &body))
		return body
	}
	var last struct {
		UID    string `json:"uid"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(show(failing.UID)["last_run"], &last))
	require.Equal(t, latest, last.UID)
	require.Equal(t, "failed", last.Status)
	never, present := show(idle.UID)["last_run"]
	require.True(t, present, "a job that never ran reports last_run as null, not absent")
	require.Equal(t, "null", string(never))

	type listed struct {
		Jobs []struct {
			UID string `json:"uid"`
		} `json:"jobs"`
		LastRuns map[string]struct {
			UID string `json:"uid"`
		} `json:"last_runs"`
	}
	list := func(query string) (int, []string, listed) {
		code, raw := cronHTTP(t, env, http.MethodGet, base+"/jobs"+query, nil)
		var page listed
		if code == http.StatusOK {
			require.NoError(t, json.Unmarshal(raw, &page))
		}
		ids := []string{}
		for _, job := range page.Jobs {
			ids = append(ids, job.UID)
		}
		slices.Sort(ids)
		return code, ids, page
	}
	code, ids, page := list("")
	require.Equal(t, http.StatusOK, code)
	require.ElementsMatch(t, []string{failing.UID, idle.UID}, ids)
	require.Len(t, page.LastRuns, 1)
	require.Equal(t, latest, page.LastRuns[failing.UID].UID)

	code, ids, _ = list("?status=failed")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{failing.UID}, ids)
	code, ids, _ = list("?status=succeeded")
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, ids, "only the latest run's status selects a job")
	code, ids, page = list("?status=never_ran")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{idle.UID}, ids)
	require.Empty(t, page.LastRuns)
	code, ids, _ = list("?status=never_ran&status=failed")
	require.Equal(t, http.StatusOK, code)
	require.ElementsMatch(t, []string{failing.UID, idle.UID}, ids)
	code, _, _ = list("?status=&status=failed")
	require.Equal(t, http.StatusBadRequest, code)
	code, _, _ = list("?status=failed&status=")
	require.Equal(t, http.StatusBadRequest, code)
	code, _, _ = list("?status=bogus")
	require.Equal(t, http.StatusBadRequest, code)
}

func TestCronJobStatusFilterSkipsUnselectedStaleness(t *testing.T) {
	var calls []string
	var scans int
	var fault func(string) error
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *daemon.ServerConfig) {
		cfg.DB = stalenessJobFaultStore{Storage: cfg.DB, fault: &fault, calls: &calls, scans: &scans}
	})
	project := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Running", Actor: "worker", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: cronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	fault = func(string) error { return errors.New("unexpected job read") }
	code, raw := cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs?status=failed", project.ID), nil)
	require.Equalf(t, http.StatusOK, code, "%s", raw)
	require.Empty(t, calls)
	code, raw = cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs?status=running", project.ID), nil)
	require.Equalf(t, http.StatusOK, code, "%s", raw)
	require.Contains(t, string(raw), `"staleness"`)
	require.Empty(t, calls)
}
