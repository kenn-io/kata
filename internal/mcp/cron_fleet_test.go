package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
)

func putCronFleetJob(t *testing.T, f cronFixture, projectID int64, actor string) (db.CronJob, cron.JobDefinition) {
	t.Helper()
	raw, err := json.Marshal(cronDefinition())
	require.NoError(t, err)
	definition, err := cron.ParseJob(raw)
	require.NoError(t, err)
	job, _, err := f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: projectID, Name: "Inspect", Actor: actor, Definition: definition})
	require.NoError(t, err)
	return job, definition
}

func seedCronFleetRuns(t *testing.T, f cronFixture, p db.Project) (db.CronJob, []string) {
	t.Helper()
	job, _ := putCronFleetJob(t, f, p.ID, "operator")
	runs := []string{}
	for n, status := range []string{"failed", "succeeded", "cancelled"} {
		id, err := uid.New()
		require.NoError(t, err)
		label, handle := []string{"executor-a", "executor-b", "executor-c"}[n], []string{"runner-a", "runner-b", "runner-c"}[n]
		_, err = f.store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "operator", Status: status, ExecutorLabel: &label, Teammate: &handle, Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		runs = append(runs, id)
	}
	return job, runs
}

func TestCronFleetMCPExecutorLabelPreservesWhitespace(t *testing.T) {
	f := newCronFixture(t)
	job, _ := putCronFleetJob(t, f, f.project.ID, "operator")
	var ids []string
	for _, label := range []string{" runtime ", "runtime"} {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = f.store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: f.project.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "operator", Status: "failed", ExecutorLabel: &label, Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		ids = append(ids, id)
	}
	for name, session := range map[string]*sdkmcp.ClientSession{
		"project": f.session,
		"fleet":   connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "operator", Version: "test"}),
	} {
		t.Run(name, func(t *testing.T) {
			out := cronOK(t, session, "cron_runs", map[string]any{"executor_label": []string{" runtime "}})
			runs := out["runs"].([]any)
			require.Len(t, runs, 1)
			require.Equal(t, ids[0], runs[0].(map[string]any)["uid"])
			require.Equal(t, []any{" runtime "}, out["filters"].(map[string]any)["executor_label"])
		})
	}
}

// Contract (#831 slice 2 + #682): job and run lists read one project in a bound
// scope or with a named project, and otherwise the whole startup scope.
// Job lists carry last_runs and filter by latest-run status; run filters repeat
// like the API's and are echoed.
func TestCronFleetMCPScopesAndFilters(t *testing.T) {
	f := newCronFixture(t)
	other, err := f.store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	jobA, runsA := seedCronFleetRuns(t, f, f.project)
	jobB, runsB := seedCronFleetRuns(t, f, other)
	idleA, _ := putCronFleetJob(t, f, f.project.ID, "operator")
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name}})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name})
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		scope     *Scope
		wantJobs  int
		wantRan   int
		wantRuns  int
		wantOther bool
	}{
		{"bound", bound, 2, 1, 3, false},
		{"allowlist", allow, 2, 1, 3, false},
		{"all", NewAllScope(), 3, 2, 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := connectTestServerWithOptions(t, Options{Client: f.client, Scope: tc.scope, Actor: "operator", Teammate: "inherited-runner", Version: "test"})
			jobsOut := cronOK(t, session, "cron_jobs", map[string]any{})
			require.Len(t, jobsOut["jobs"].([]any), tc.wantJobs)
			lastRuns := jobsOut["last_runs"].(map[string]any)
			require.Len(t, lastRuns, tc.wantRan)
			require.Equal(t, runsA[2], lastRuns[jobA.UID].(map[string]any)["uid"])
			require.NotContains(t, lastRuns, idleA.UID)
			if tc.wantOther {
				require.Equal(t, runsB[2], lastRuns[jobB.UID].(map[string]any)["uid"])
			}

			byStatus := cronOK(t, session, "cron_jobs", map[string]any{"status": []string{"cancelled"}})
			require.Len(t, byStatus["jobs"].([]any), tc.wantRan)
			neverRan := cronOK(t, session, "cron_jobs", map[string]any{"status": []string{"never_ran"}})
			require.Len(t, neverRan["jobs"].([]any), 1)
			require.Empty(t, neverRan["last_runs"])

			require.Len(t, cronOK(t, session, "cron_runs", map[string]any{})["runs"].([]any), tc.wantRuns)

			// Exercise teammate, executor_label, and since independently so a
			// dropped wire parameter cannot hide behind another filter or local echo.
			byTeammate := cronOK(t, session, "cron_runs", map[string]any{"teammate": []string{"runner-b"}})["runs"].([]any)
			wantTeammate := []string{runsA[1]}
			if tc.wantOther {
				wantTeammate = append(wantTeammate, runsB[1])
			}
			gotTeammate := make([]string, 0, len(byTeammate))
			for _, row := range byTeammate {
				gotTeammate = append(gotTeammate, row.(map[string]any)["uid"].(string))
			}
			require.ElementsMatch(t, wantTeammate, gotTeammate)

			byExecutor := cronOK(t, session, "cron_runs", map[string]any{"executor_label": []string{"executor-c"}})["runs"].([]any)
			wantExecutor := []string{runsA[2]}
			if tc.wantOther {
				wantExecutor = append(wantExecutor, runsB[2])
			}
			gotExecutor := make([]string, 0, len(byExecutor))
			for _, row := range byExecutor {
				gotExecutor = append(gotExecutor, row.(map[string]any)["uid"].(string))
			}
			require.ElementsMatch(t, wantExecutor, gotExecutor)

			futureCutoff := cronOK(t, session, "cron_runs", map[string]any{"since": "2999-01-01T00:00:00Z"})
			require.Empty(t, futureCutoff["runs"])
			require.Equal(t, "2999-01-01T00:00:00Z", futureCutoff["filters"].(map[string]any)["since"])

			filtered := cronOK(t, session, "cron_runs", map[string]any{"status": []string{"failed", "failed"}, "executor_label": []string{"executor-a"}, "teammate": []string{"runner-a"}, "since": "2000-01-01T00:00:00Z"})
			require.Len(t, filtered["runs"].([]any), tc.wantRan)
			echo := filtered["filters"].(map[string]any)
			require.Equal(t, []any{"failed"}, echo["status"])
			require.Equal(t, []any{"executor-a"}, echo["executor_label"])
			require.Equal(t, []any{"runner-a"}, echo["teammate"])
			require.Equal(t, "2000-01-01T00:00:00Z", echo["since"])
			if tc.name != "bound" {
				require.Len(t, cronOK(t, session, "cron_jobs", map[string]any{"project": f.project.Name})["jobs"].([]any), 2)
				named := cronOK(t, session, "cron_runs", map[string]any{"project": " " + f.project.Name + " "})
				require.Len(t, named["runs"].([]any), 3)
			}
		})
	}
}

// Job authors, editors, and latest-run actors are displayed without federation
// identity suffixes for both project and fleet reads.
func TestCronFleetMCPJobAttribution(t *testing.T) {
	f := newCronFixture(t)
	const suffix = " [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	job, definition := putCronFleetJob(t, f, f.project.ID, "creator"+suffix)
	updated, _, err := f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.project.ID, UID: job.UID, Name: job.Name, Actor: "editor" + suffix, Definition: definition, ExpectedEventUID: job.DefinitionEventUID})
	require.NoError(t, err)
	runID, err := uid.New()
	require.NoError(t, err)
	_, err = f.store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: f.project.ID, UID: runID, JobUID: &updated.UID, DefinitionEventUID: &updated.DefinitionEventUID, Actor: "runner" + suffix, Status: "succeeded", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	fleet := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	for name, session := range map[string]*sdkmcp.ClientSession{"project": f.session, "fleet": fleet} {
		t.Run(name, func(t *testing.T) {
			out := cronOK(t, session, "cron_jobs", map[string]any{})
			jobs := out["jobs"].([]any)
			require.Len(t, jobs, 1)
			row := jobs[0].(map[string]any)
			require.Equal(t, "creator", row["author"])
			require.Equal(t, "editor", row["updated_by"])
			lastRun := out["last_runs"].(map[string]any)[updated.UID].(map[string]any)
			require.Equal(t, "runner", lastRun["actor"])
		})
	}
}

// Contract: a blank project selects the bound project but never widens a fleet read.
func TestCronFleetMCPBlankProject(t *testing.T) {
	f := newCronFixture(t)
	seedCronFleetRuns(t, f, f.project)
	require.Len(t, cronOK(t, f.session, "cron_jobs", map[string]any{"project": ""})["jobs"].([]any), 1)
	runs := cronOK(t, f.session, "cron_runs", map[string]any{"project": " ", "job_uid": "", "before_uid": ""})
	require.Len(t, runs["runs"].([]any), 3)
	all := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	for _, name := range []string{"cron_jobs", "cron_runs"} {
		t.Run(name, func(t *testing.T) {
			for _, value := range []any{"", " ", nil} {
				result := cronCall(t, all, name, map[string]any{"project": value})
				require.True(t, result.IsError, "%s: explicit project %#v", name, value)
			}
		})
	}
}

// Contract: explicit empty filters are rejected by the input schema.
func TestCronFleetMCPRejectsExplicitBlankValues(t *testing.T) {
	f := newCronFixture(t)
	for _, value := range []any{[]string{""}, []string{" "}, []string{}, nil} {
		result := cronCall(t, f.session, "cron_jobs", map[string]any{"status": value})
		require.True(t, result.IsError, "cron_jobs status=%#v", value)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "status")
	}
	empties := map[string][]any{"since": {nil}}
	for _, field := range []string{"status", "issue_uid", "executor_label", "teammate"} {
		empties[field] = []any{[]string{""}, []string{" "}, []string{}, nil}
	}
	for field, values := range empties {
		for _, value := range values {
			result := cronCall(t, f.session, "cron_runs", map[string]any{field: value})
			require.True(t, result.IsError, "%s=%#v", field, value)
			require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, field)
		}
	}
}

// Contract: an empty fleet page still reports its applied filters, and an
// all-project read goes straight to the fleet route without the catalog.
func TestCronFleetMCPAllScopeUsesFleetRoute(t *testing.T) {
	f := newCronFixture(t)
	var mu sync.Mutex
	paths := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		f.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	result := cronOK(t, session, "cron_runs", map[string]any{"teammate": []string{"runner-z"}})
	require.Empty(t, result["runs"])
	require.Equal(t, []any{"runner-z"}, result["filters"].(map[string]any)["teammate"])
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, paths, "/api/v1/cron/runs")
	require.NotContains(t, paths, "/api/v1/projects")
}

// Contract: an allowlist that no longer resolves fails closed.
func TestCronFleetMCPUnavailableAllowlistNeverBroadens(t *testing.T) {
	f := newCronFixture(t)
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name}})
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: f.client, Scope: allow, Actor: "operator", Version: "test"})
	_, _, err = f.store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: f.project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	for _, name := range []string{"cron_jobs", "cron_runs"} {
		result := cronCall(t, session, name, map[string]any{})
		require.True(t, result.IsError, "an unavailable fixed scope must fail closed")
	}
}

// Contract: job and cursor UIDs keep their trimmed, case-insensitive input.
func TestCronFleetMCPTrimsUIDs(t *testing.T) {
	f := newCronFixture(t)
	_, runs := seedCronFleetRuns(t, f, f.project)
	page := cronOK(t, f.session, "cron_runs", map[string]any{"before_uid": "  " + strings.ToLower(runs[2]) + " ", "limit": 1})
	require.Equal(t, runs[1], page["runs"].([]any)[0].(map[string]any)["uid"])
}

// Contract: old daemons are refused by API version for fleet reads, new run
// filters, and job status filters, while unfiltered project reads keep working.
func TestCronFleetMCPOldDaemon(t *testing.T) {
	f := newCronFixture(t)
	version := "0.108.0"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + version + `"}`))
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	fleet := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	for _, name := range []string{"cron_jobs", "cron_runs"} {
		result := cronCall(t, fleet, name, map[string]any{})
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, cron.APIVersionFleetReads)
	}
	bound := connectTestServerWithOptions(t, Options{Client: client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "operator", Version: "test"})
	cronOK(t, bound, "cron_runs", map[string]any{})
	for field, value := range map[string]any{
		"since":          "2000-01-01T00:00:00Z",
		"issue_uid":      []string{"01ARZ3NDEKTSV4RRFFQ69G5FA0"},
		"executor_label": []string{"runner"},
		"teammate":       []string{"runner"},
	} {
		result := cronCall(t, bound, "cron_runs", map[string]any{field: value})
		require.True(t, result.IsError, field)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, cron.APIVersionFleetReads)
	}
	version = "0.116.0"
	result := cronCall(t, bound, "cron_jobs", map[string]any{"status": []string{"failed"}})
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, cron.APIVersionJobLastRun)
}

// Project job reads retain the existing response keys even when unset.
func TestCronFleetMCPProjectJobsEmptyFields(t *testing.T) {
	f := newCronFixture(t)
	out := cronOK(t, f.session, "cron_jobs", map[string]any{})
	require.Contains(t, out, "passovers")
	require.Contains(t, out, "project_pause")
	require.Contains(t, out, "last_runs")
	require.Nil(t, out["project_pause"])
	schema := cronOutputSchema[CronJobsOutput]("kata.cron_jobs")
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	require.NoError(t, resolved.Validate(out))
}
