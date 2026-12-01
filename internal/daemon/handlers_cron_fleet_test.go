package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
	for key, value := range fields {
		body[key] = value
	}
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
func TestCronFleetRunFilters(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	issues := make([]string, 3)
	for n := range issues {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Task %d", n), Author: "operator"})
		require.NoError(t, err)
		issues[n] = issue.UID
	}
	runs := make([]string, 3)
	for n, status := range []string{"failed", "cancelled", "succeeded"} {
		runs[n] = observeCronFleetRun(t, env, project.ID, job, map[string]any{"status": status, "issue_uid": issues[n], "executor_label": fmt.Sprintf("executor-%d", n), "teammate": fmt.Sprintf("runner-%d", n)})
	}
	query := "?status=failed&status=cancelled&status=succeeded" +
		"&issue_uid=" + issues[0] + "&issue_uid=" + issues[1] + "&issue_uid=" + issues[2] +
		"&executor_label=executor-0&executor_label=executor-1" +
		"&teammate=runner-1&teammate=runner-0" +
		"&since=2000-01-01T00:00:00Z&since=2001-01-01T00:00:00%2B01:00"
	for _, path := range []string{fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID), "/api/v1/cron/runs"} {
		page := readCronFleetRuns(t, env, path+query+"&limit=1")
		require.Equal(t, []string{runs[1]}, cronFleetRunUIDs(page))
		require.Equal(t, runs[1], page.NextBeforeUID)
		require.Equal(t, []any{"cancelled", "failed", "succeeded"}, page.Filters["status"])
		require.ElementsMatch(t, []any{issues[0], issues[1], issues[2]}, page.Filters["issue_uid"])
		require.Equal(t, []any{"executor-0", "executor-1"}, page.Filters["executor_label"])
		require.Equal(t, []any{"runner-0", "runner-1"}, page.Filters["teammate"])
		require.Equal(t, "2000-12-31T23:00:00Z", page.Filters["since"], "the latest since bound applies, in UTC")
		next := readCronFleetRuns(t, env, path+query+"&limit=1&before_uid="+page.NextBeforeUID)
		require.Equal(t, []string{runs[0]}, cronFleetRunUIDs(next))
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
	}
}

// Contract: a filter selects every executor label the observe route accepts,
// including stored labels the old filter rejected (SQLite keeps a NUL byte).
func TestCronFleetFindsAcceptedExecutorLabel(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	want := observeCronFleetRun(t, env, project.ID, job, map[string]any{"status": "failed", "executor_label": "runtime\u0000suffix"})
	observeCronFleetRun(t, env, project.ID, job, map[string]any{"status": "failed", "executor_label": "runtime"})
	for _, path := range []string{fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID), "/api/v1/cron/runs"} {
		page := readCronFleetRuns(t, env, path+"?executor_label=runtime%00suffix")
		require.Equal(t, []string{want}, cronFleetRunUIDs(page))
		require.Equal(t, []any{"runtime\x00suffix"}, page.Filters["executor_label"])
	}
}

// Contract: the same cursor outside the selected history gets the same error
// on the project and fleet routes.
func TestCronFleetCursorOutsideScope(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	other := seedProject(t, env, "other-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: other.ID, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	foreign := observeCronFleetRun(t, env, other.ID, job, map[string]any{"status": "failed"})
	missing := cronHTTPUID(t)
	for _, target := range []string{
		fmt.Sprintf("/api/v1/projects/%d/cron/runs?before_uid=%s", project.ID, foreign),
		fmt.Sprintf("/api/v1/cron/runs?project_ids=%d&before_uid=%s", project.ID, foreign),
		fmt.Sprintf("/api/v1/projects/%d/cron/runs?before_uid=%s", project.ID, missing),
		"/api/v1/cron/runs?before_uid=" + missing,
	} {
		code, raw := cronHTTP(t, env, http.MethodGet, target, nil)
		require.Equalf(t, 404, code, "%s: %s", target, raw)
		require.Containsf(t, string(raw), `"not_found"`, "%s", target)
	}
}

func TestCronFleetProjectAuthorization(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		var publicRunUID, privateRunUID string
		for _, p := range []db.Project{f.public, f.private} {
			job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "member", Definition: cronHTTPDefinition(t)})
			require.NoError(t, err)
			runUID := cronHTTPUID(t)
			_, err = store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "member", Status: "failed", Summary: cron.Summary{Version: 1}})
			require.NoError(t, err)
			if p.ID == f.public.ID {
				publicRunUID = runUID
			} else {
				privateRunUID = runUID
			}
		}
		for _, path := range []string{"/api/v1/cron/jobs", "/api/v1/cron/runs"} {
			code, _, raw := f.request(t, http.MethodGet, path, "nonmember", nil, nil)
			require.Equalf(t, 200, code, "%s", raw)
			require.NotContains(t, string(raw), f.private.UID)
			if path == "/api/v1/cron/runs" {
				var out struct {
					Runs []struct {
						UID string `json:"uid"`
					} `json:"runs"`
				}
				require.NoError(t, json.Unmarshal(raw, &out))
				uids := make([]string, 0, len(out.Runs))
				for _, run := range out.Runs {
					uids = append(uids, run.UID)
				}
				require.Contains(t, uids, publicRunUID)
				require.NotContains(t, uids, privateRunUID)
			}
			code, _, raw = f.request(t, http.MethodGet, fmt.Sprintf("%s?project_ids=%d", path, f.private.ID), "nonmember", nil, nil)
			require.Equalf(t, 404, code, "%s", raw)
			for _, bad := range []string{"", "0", "-1", "garbage"} {
				code, _, raw = f.request(t, http.MethodGet, path+"?project_ids="+bad, "admin", nil, nil)
				require.Equalf(t, 400, code, "%s", raw)
			}
		}
		code, _, raw := f.request(t, http.MethodGet, "/api/v1/cron/jobs", "nonmember", nil, nil)
		require.Equal(t, 200, code)
		require.Contains(t, string(raw), f.public.UID)
	})
}

func TestCronFleetHostAuthorization(t *testing.T) {
	env := testenv.New(t)
	project := seedProject(t, env, "example-project")
	host := &capabilitiesReadHost{projectID: project.ID}
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, path := range []string{"/api/v1/cron/jobs", "/api/v1/cron/runs"} {
		for _, explicit := range []bool{true, false} {
			target := path
			if explicit {
				target += fmt.Sprintf("?project_ids=%d", project.ID)
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "reader", Actor: "reader"}))
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			want := 404
			if explicit {
				want = 200
			}
			require.Equalf(t, want, response.Code, "%s", response.Body.String())
		}
	}
	require.Len(t, host.calls, 4)
}

func TestCronFleetFilterValidation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	for _, path := range []string{"/api/v1/cron/runs", fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)} {
		for _, query := range []string{"status=bogus", "status=failed&status=bogus", "status=", "issue_uid=bad", "issue_uid=", "executor_label=%20", "executor_label=", "executor_label=a&executor_label=", "teammate=bad/name", "teammate=", "since=yesterday", "since=", "since=2000-01-01T00:00:00Z&since=", "status=failed%ZZ"} {
			code, raw := cronHTTP(t, env, http.MethodGet, path+"?"+query, nil)
			require.Equalf(t, 400, code, "%s: %s", query, raw)
		}
	}
}

func TestCronFleetIssueScopedDenial(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project := seedProject(t, env, "example-project")
	root := createScopedHTTPTestIssue(t, env, project.ID, "Root", nil)
	expires := time.Now().UTC().Add(time.Hour)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: &expires})
	require.NoError(t, err)
	for _, path := range []string{"/api/v1/cron/jobs", "/api/v1/cron/runs", fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), fmt.Sprintf("/api/v1/projects/%d/cron/runs", project.ID)} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+path, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer worker-token")
		response, err := env.HTTP.Do(request)
		require.NoError(t, err)
		raw := readClose(t, response)
		require.Equalf(t, 403, response.StatusCode, "%s", raw)
		require.Contains(t, string(raw), "scoped_operation_forbidden")
	}
}
