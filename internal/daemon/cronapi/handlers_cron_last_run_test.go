package cronapi_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronJobLastRunAndStatusFilter(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	other := daemontest.SeedProject(t, env, "other-project")
	put := func(projectID int64, name string) db.CronJob {
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: projectID, Name: name, Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		return job
	}
	failing, idle := put(project.ID, "Failing"), put(project.ID, "Idle")
	otherIdle := put(other.ID, "OtherIdle")
	base := fmt.Sprintf("/api/v1/projects/%d/cron", project.ID)
	var latest string
	for _, status := range []string{"succeeded", "failed"} {
		latest = daemontest.CronHTTPUID(t)
		body := map[string]any{"actor": "worker", "job_uid": failing.UID, "definition_event_uid": failing.DefinitionEventUID, "status": status, "summary": map[string]any{"version": 1}, "expected_revision": 0}
		code, raw := daemontest.CronHTTP(t, env, http.MethodPut, base+"/runs/"+latest, body)
		require.Equalf(t, http.StatusOK, code, "%s", raw)
	}

	show := func(uid string) map[string]jsontext.Value {
		code, raw := daemontest.CronHTTP(t, env, http.MethodGet, base+"/jobs/"+uid, nil)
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
		Projects []struct {
			ID int64 `json:"id"`
		} `json:"projects"`
	}
	list := func(path string) (int, []string, listed) {
		code, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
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

	// Single-project job list.
	code, ids, page := list(base + "/jobs")
	require.Equal(t, http.StatusOK, code)
	require.ElementsMatch(t, []string{failing.UID, idle.UID}, ids)
	require.Len(t, page.LastRuns, 1)
	require.Equal(t, latest, page.LastRuns[failing.UID].UID)

	for _, prefix := range []string{base + "/jobs", "/api/v1/cron/jobs"} {
		wantIdle := []string{idle.UID}
		if prefix == "/api/v1/cron/jobs" {
			wantIdle = []string{idle.UID, otherIdle.UID}
		}
		code, ids, _ = list(prefix + "?status=failed")
		require.Equal(t, http.StatusOK, code, prefix)
		require.Equal(t, []string{failing.UID}, ids, prefix)
		code, ids, _ = list(prefix + "?status=succeeded")
		require.Equal(t, http.StatusOK, code, prefix)
		require.Empty(t, ids, "only the latest run's status selects a job (%s)", prefix)
		code, ids, page = list(prefix + "?status=never_ran")
		require.Equal(t, http.StatusOK, code, prefix)
		require.ElementsMatch(t, wantIdle, ids, prefix)
		require.Empty(t, page.LastRuns, prefix)
		code, ids, page = list(prefix + "?status=never_ran&status=failed")
		require.Equal(t, http.StatusOK, code, prefix)
		require.ElementsMatch(t, append([]string{failing.UID}, wantIdle...), ids, prefix)
		require.Len(t, page.LastRuns, 1, prefix)
		require.Equal(t, latest, page.LastRuns[failing.UID].UID, prefix)
		for _, bad := range []string{"?status=&status=failed", "?status=failed&status=", "?status=bogus", "?status=failed&status=bogus"} {
			code, _, _ = list(prefix + bad)
			require.Equal(t, http.StatusBadRequest, code, prefix+bad)
		}
	}

	// Fleet list projects label only surviving jobs' projects.
	code, _, page = list("/api/v1/cron/jobs?status=failed")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, page.Projects, 1)
	require.Equal(t, project.ID, page.Projects[0].ID)
}

func TestCronJobRunningLastRunIncludesStaleness(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Running", Actor: "worker", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: daemontest.CronHTTPUID(t), JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	for _, target := range []string{
		fmt.Sprintf("/api/v1/projects/%d/cron/jobs?status=running", project.ID),
		"/api/v1/cron/jobs?status=running",
	} {
		code, raw := daemontest.CronHTTP(t, env, http.MethodGet, target, nil)
		require.Equalf(t, http.StatusOK, code, "%s: %s", target, raw)
		var page struct {
			LastRuns map[string]struct {
				Staleness *jsontext.Value `json:"staleness"`
			} `json:"last_runs"`
		}
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Contains(t, page.LastRuns, job.UID, target)
		require.NotNil(t, page.LastRuns[job.UID].Staleness, target)
	}
}
