package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type cronFleetRunPage struct {
	Runs          []db.CronRun   `json:"runs"`
	NextBeforeUID string         `json:"next_before_uid"`
	Filters       map[string]any `json:"filters"`
	Projects      []struct {
		ID   int64  `json:"id"`
		UID  string `json:"uid"`
		Name string `json:"name"`
	} `json:"projects"`
}

// observeCronFleetRun records one run through the public write route.
func observeCronFleetRun(t *testing.T, env *testenv.Env, projectID int64, job db.CronJob, fields map[string]any) string {
	t.Helper()
	id := cronHTTPUID(t)
	body := map[string]any{"actor": "operator", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "summary": map[string]any{"version": 1}, "expected_revision": 0}
	maps.Copy(body, fields)
	code, raw := cronHTTP(t, env, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", projectID, id), body)
	require.Equalf(t, 200, code, "%s", raw)
	return id
}

func readCronFleetRuns(t *testing.T, env *testenv.Env, path string) cronFleetRunPage {
	t.Helper()
	code, raw := cronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 200, code, "%s", raw)
	var out cronFleetRunPage
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func cronFleetRunUIDs(page cronFleetRunPage) []string {
	out := []string{}
	for _, run := range page.Runs {
		out = append(out, run.UID)
	}
	return out
}

// Contract (#831): both run lists accept repeated status, issue_uid,
// executor_label, teammate and since. Values of one field are alternatives,
// fields intersect before the page limit, and the echo carries every value.
// A filter selects every executor label the observe route accepts (SQLite
// keeps a NUL byte), and a cursor outside the selection is not found.
func TestCronFleetRunReads(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	other := seedProject(t, env, "other-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	otherJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: other.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	issues := make([]string, 3)
	for n := range issues {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Task %d", n), Author: "operator"})
		require.NoError(t, err)
		issues[n] = issue.UID
	}
	runs := make([]string, 3)
	for n, status := range []string{"failed", "cancelled", "succeeded"} {
		fields := map[string]any{"status": status, "issue_uid": issues[n], "executor_label": fmt.Sprintf("executor-%d", n), "teammate": fmt.Sprintf("runner-%d", n)}
		if n == 0 {
			fields["summary"] = map[string]any{"version": 1, "reason": "agent_quota"}
		}
		runs[n] = observeCronFleetRun(t, env, project.ID, job, fields)
	}
	labelled := observeCronFleetRun(t, env, project.ID, job, map[string]any{"status": "failed", "executor_label": "runtime\u0000suffix"})
	nearMiss := observeCronFleetRun(t, env, project.ID, job, map[string]any{"status": "failed", "executor_label": "runtime", "summary": map[string]any{"version": 1, "message": "reason: agent_quota\ndetails"}})
	foreign := observeCronFleetRun(t, env, other.ID, otherJob, map[string]any{"status": "failed"})
	projectPath := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)

	// Existing CLI clients send empty job_uid and before_uid on unfiltered reads.
	legacy := readCronFleetRuns(t, env, projectPath+"?job_uid=&before_uid=")
	require.ElementsMatch(t, []string{runs[0], runs[1], runs[2], labelled, nearMiss}, cronFleetRunUIDs(legacy))

	query := "?status=failed&status=cancelled&status=succeeded" +
		"&issue_uid=" + issues[0] + "&issue_uid=" + issues[1] + "&issue_uid=" + issues[2] +
		"&executor_label=executor-0&executor_label=executor-1" +
		"&teammate=runner-1&teammate=runner-0" +
		"&since=2000-01-01T00:00:00Z&since=2001-01-01T00:00:00%2B01:00"
	for _, path := range []string{projectPath, "/api/v1/cron/runs"} {
		page := readCronFleetRuns(t, env, path+query+"&limit=1")
		require.Equal(t, []string{runs[1]}, cronFleetRunUIDs(page))
		require.Equal(t, runs[1], page.NextBeforeUID)
		require.Equal(t, []any{"cancelled", "failed", "succeeded"}, page.Filters["status"])
		require.ElementsMatch(t, []any{issues[0], issues[1], issues[2]}, page.Filters["issue_uid"])
		require.Equal(t, []any{"executor-0", "executor-1"}, page.Filters["executor_label"])
		require.Equal(t, []any{"runner-0", "runner-1"}, page.Filters["teammate"])
		require.Equal(t, "2000-12-31T23:00:00Z", page.Filters["since"], "the latest since bound applies, in UTC")
		if path == "/api/v1/cron/runs" {
			require.Len(t, page.Projects, 1)
			require.Equal(t, project.ID, page.Projects[0].ID)
			require.Equal(t, project.UID, page.Projects[0].UID)
			require.Equal(t, project.Name, page.Projects[0].Name)
		}
		future := readCronFleetRuns(t, env, path+"?since=2000-01-01T00:00:00Z&since=2999-01-01T00:00:00Z&teammate=runner-0")
		require.Empty(t, future.Runs)
		require.Equal(t, "2999-01-01T00:00:00Z", future.Filters["since"])
		require.Equal(t, []any{"runner-0"}, future.Filters["teammate"], "an empty page still echoes its filters")
		label := readCronFleetRuns(t, env, path+"?executor_label=runtime%00suffix")
		require.Equal(t, []string{labelled}, cronFleetRunUIDs(label))
		require.Equal(t, []any{"runtime\x00suffix"}, label.Filters["executor_label"])
		byReason := readCronFleetRuns(t, env, path+"?reason=agent_quota")
		require.ElementsMatch(t, []string{runs[0], nearMiss}, cronFleetRunUIDs(byReason))
		require.Equal(t, "agent_quota", byReason.Filters["reason"])
	}
	pagedJob := readCronFleetRuns(t, env, "/api/v1/cron/runs?job_uid="+job.UID+"&before_uid="+nearMiss)
	require.ElementsMatch(t, []string{runs[0], runs[1], runs[2], labelled}, cronFleetRunUIDs(pagedJob))
	require.Equal(t, job.UID, pagedJob.Filters["job_uid"])
	for _, target := range []string{
		projectPath + "?before_uid=" + foreign,
		fmt.Sprintf("/api/v1/cron/runs?project_ids=%d&before_uid=%s", project.ID, foreign),
	} {
		code, raw := cronHTTP(t, env, http.MethodGet, target, nil)
		require.Equalf(t, 404, code, "%s: %s", target, raw)
		require.Containsf(t, string(raw), `"not_found"`, "%s", target)
	}
}

func TestCronFleetProjectAuthorization(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		visible, hidden := map[string]string{}, map[string]string{}
		for _, p := range []db.Project{f.public, f.private} {
			job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "member", Definition: cronHTTPDefinition(t)})
			require.NoError(t, err)
			runUID := cronHTTPUID(t)
			_, err = store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "member", Status: "failed", Summary: cron.Summary{Version: 1}})
			require.NoError(t, err)
			uids := hidden
			if p.ID == f.public.ID {
				uids = visible
			}
			uids["/api/v1/cron/jobs"], uids["/api/v1/cron/runs"] = job.UID, runUID
		}
		for _, path := range []string{"/api/v1/cron/jobs", "/api/v1/cron/runs"} {
			code, _, raw := f.request(t, http.MethodGet, path, "nonmember", nil, nil)
			require.Equalf(t, 200, code, "%s", raw)
			require.Contains(t, string(raw), visible[path])
			require.Contains(t, string(raw), f.public.UID)
			require.NotContains(t, string(raw), hidden[path])
			require.NotContains(t, string(raw), f.private.UID)
			code, _, raw = f.request(t, http.MethodGet, fmt.Sprintf("%s?project_ids=%d", path, f.private.ID), "nonmember", nil, nil)
			require.Equalf(t, 404, code, "%s", raw)
		}
	})
}

// Contract: a project-scoped host reads only an explicit selection of its
// project. Request parsing rejects an empty selection or a blank filter with
// 400 before any authorization; the handlers map invalid filters to 400 after
// it.
func TestCronFleetHostAuthorization(t *testing.T) {
	env := testenv.New(t)
	project := seedProject(t, env, "example-project")
	host := &capabilitiesReadHost{projectID: project.ID}
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	scoped := fmt.Sprintf("?project_ids=%d", project.ID)
	projectRuns := fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)
	for _, tc := range []struct {
		target     string
		want       int
		authorized bool
	}{
		{"/api/v1/cron/jobs" + scoped, 200, true},
		{"/api/v1/cron/jobs", 404, true},
		{"/api/v1/cron/runs" + scoped, 200, true},
		{"/api/v1/cron/runs", 404, true},
		{"/api/v1/cron/runs" + scoped + "&status=failed&status=bogus", 400, false},
		{"/api/v1/cron/runs" + scoped + "&since=yesterday", 400, true},
		{projectRuns + "?status=failed&status=bogus", 400, true},
		{projectRuns + "?since=yesterday", 400, true},
		{"/api/v1/cron/jobs?project_ids=", 400, false},
		{"/api/v1/cron/runs?project_ids=", 400, false},
		{"/api/v1/cron/runs?status=", 400, false},
	} {
		before := len(host.calls)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, nil)
		request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "reader", Actor: "reader"}))
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		require.Equalf(t, tc.want, response.Code, "%s: %s", tc.target, response.Body.String())
		calls := 0
		if tc.authorized {
			calls = 1
		}
		require.Lenf(t, host.calls, before+calls, "%s", tc.target)
	}
}
