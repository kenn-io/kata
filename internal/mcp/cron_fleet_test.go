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

func seedCronFleetRuns(t *testing.T, f cronFixture, p db.Project) []string {
	t.Helper()
	defRaw, err := json.Marshal(cronDefinition())
	require.NoError(t, err)
	def, err := cron.ParseJob(defRaw)
	require.NoError(t, err)
	job, _, err := f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "operator", Definition: def})
	require.NoError(t, err)
	runs := []string{}
	for n, status := range []string{"failed", "succeeded", "cancelled"} {
		id, err := uid.New()
		require.NoError(t, err)
		label, handle := []string{"executor-a", "executor-b", "executor-c"}[n], []string{"runner-a", "runner-b", "runner-c"}[n]
		_, err = f.store.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: p.ID, UID: id, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "operator", Status: status, ExecutorLabel: &label, Teammate: &handle, Summary: cron.Summary{Version: 1}})
		require.NoError(t, err)
		runs = append(runs, id)
	}
	return runs
}

func TestCronFleetMCPExecutorLabelPreservesWhitespace(t *testing.T) {
	f := newCronFixture(t)
	raw, err := json.Marshal(cronDefinition())
	require.NoError(t, err)
	definition, err := cron.ParseJob(raw)
	require.NoError(t, err)
	job, _, err := f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.project.ID, Name: "Inspect", Actor: "operator", Definition: definition})
	require.NoError(t, err)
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

// Contract (#831 slice 2): job and run lists read one project in a bound
// scope or with a named project, and otherwise the whole startup scope.
// Run filters repeat like the API's and are echoed.
func TestCronFleetMCPScopesAndFilters(t *testing.T) {
	f := newCronFixture(t)
	other, err := f.store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	seedCronFleetRuns(t, f, f.project)
	seedCronFleetRuns(t, f, other)
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name}})
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name})
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		scope *Scope
		want  int
	}{{"bound", bound, 1}, {"allowlist", allow, 1}, {"all", NewAllScope(), 2}} {
		t.Run(tc.name, func(t *testing.T) {
			session := connectTestServerWithOptions(t, Options{Client: f.client, Scope: tc.scope, Actor: "operator", Teammate: "inherited-runner", Version: "test"})
			require.Len(t, cronOK(t, session, "cron_jobs", map[string]any{})["jobs"].([]any), tc.want)
			require.Len(t, cronOK(t, session, "cron_runs", map[string]any{})["runs"].([]any), 3*tc.want)
			filtered := cronOK(t, session, "cron_runs", map[string]any{"status": []string{"failed", "succeeded"}, "executor_label": []string{"executor-b", "executor-a"}, "teammate": []string{"runner-a"}, "since": "2000-01-01T00:00:00Z"})
			require.Len(t, filtered["runs"].([]any), tc.want)
			echo := filtered["filters"].(map[string]any)
			require.Equal(t, []any{"failed", "succeeded"}, echo["status"])
			require.Equal(t, []any{"executor-a", "executor-b"}, echo["executor_label"])
			require.Equal(t, []any{"runner-a"}, echo["teammate"])
			if tc.name != "bound" {
				named := cronOK(t, session, "cron_runs", map[string]any{"project": " " + f.project.Name + " "})
				require.Len(t, named["runs"].([]any), 3)
			}
		})
	}
}

// Job authors and editors are displayed without federation identity suffixes
// for both project and fleet reads.
func TestCronFleetMCPJobAttribution(t *testing.T) {
	f := newCronFixture(t)
	const suffix = " [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	raw, err := json.Marshal(cronDefinition())
	require.NoError(t, err)
	definition, err := cron.ParseJob(raw)
	require.NoError(t, err)
	job, _, err := f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.project.ID, Name: "Inspect", Actor: "creator" + suffix, Definition: definition})
	require.NoError(t, err)
	_, _, err = f.store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.project.ID, UID: job.UID, Name: job.Name, Actor: "editor" + suffix, Definition: definition, ExpectedEventUID: job.DefinitionEventUID})
	require.NoError(t, err)
	fleet := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	for name, session := range map[string]*sdkmcp.ClientSession{"project": f.session, "fleet": fleet} {
		t.Run(name, func(t *testing.T) {
			jobs := cronOK(t, session, "cron_jobs", map[string]any{})["jobs"].([]any)
			require.Len(t, jobs, 1)
			row := jobs[0].(map[string]any)
			require.Equal(t, "creator", row["author"])
			require.Equal(t, "editor", row["updated_by"])
		})
	}
}

// Contract: a bound scope keeps treating a blank project as its bound project,
// and blank legacy job and cursor selectors as omitted.
func TestCronFleetMCPBoundScopeAcceptsBlankProject(t *testing.T) {
	f := newCronFixture(t)
	seedCronFleetRuns(t, f, f.project)
	require.Len(t, cronOK(t, f.session, "cron_jobs", map[string]any{"project": ""})["jobs"].([]any), 1)
	runs := cronOK(t, f.session, "cron_runs", map[string]any{"project": " ", "job_uid": "", "before_uid": ""})
	require.Len(t, runs["runs"].([]any), 3)
}

// Contract (#831 design ruling): an explicit empty filter is rejected in every
// scope rather than becoming an omitted predicate, and outside a bound scope an
// explicit blank project is rejected rather than widening the read.
func TestCronFleetMCPRejectsExplicitBlankValues(t *testing.T) {
	f := newCronFixture(t)
	seedCronFleetRuns(t, f, f.project)
	allow, err := NewAllowlistScope([]ProjectIdentity{{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name}})
	require.NoError(t, err)
	all := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "operator", Version: "test"})
	for _, name := range []string{"cron_jobs", "cron_runs"} {
		for _, value := range []string{"", " "} {
			result := cronCall(t, all, name, map[string]any{"project": value})
			require.True(t, result.IsError, "%s: explicit blank project must not select the fleet", name)
		}
	}
	empties := map[string][]any{"since": {"", " ", nil}}
	for _, field := range []string{"status", "issue_uid", "executor_label", "teammate"} {
		empties[field] = []any{[]string{""}, []string{" "}, []string{}, nil}
	}
	sessions := map[string]*sdkmcp.ClientSession{"bound": f.session, "allowlist": connectTestServerWithOptions(t, Options{Client: f.client, Scope: allow, Actor: "operator", Version: "test"}), "all": all}
	for scope, session := range sessions {
		for field, values := range empties {
			for _, value := range values {
				for _, project := range []any{nil, f.project.Name} {
					args := map[string]any{field: value}
					if project != nil {
						args["project"] = project
					}
					result := cronCall(t, session, "cron_runs", args)
					require.True(t, result.IsError, "%s scope: explicit %s=%#v must not remove the predicate (project %v)", scope, field, value, project)
				}
			}
		}
		require.Len(t, cronOK(t, session, "cron_runs", map[string]any{})["runs"].([]any), 3, "%s scope: omitted filters keep their defaults", scope)
	}
}

// Contract: an empty fleet page still reports its applied filters, and an
// all-project read goes straight to the fleet route without the catalog.
func TestCronFleetMCPEmptyFleetEchoesFilters(t *testing.T) {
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
	runs := seedCronFleetRuns(t, f, f.project)
	page := cronOK(t, f.session, "cron_runs", map[string]any{"before_uid": "  " + strings.ToLower(runs[2]) + " ", "limit": 1})
	require.Equal(t, runs[1], page["runs"].([]any)[0].(map[string]any)["uid"])
}

// Contract: old daemons are refused, either by version for fleet reads or by
// the missing filter echo for one project's filtered history.
func TestCronFleetMCPOldDaemon(t *testing.T) {
	f := newCronFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.78.0"}`))
		case strings.HasSuffix(r.URL.Path, "/cron/runs") && strings.HasPrefix(r.URL.Path, "/api/v1/projects/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"runs":[]}`))
		default:
			f.handler.ServeHTTP(w, r)
		}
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
	result := cronCall(t, bound, "cron_runs", map[string]any{"status": []string{"failed"}})
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, cron.APIVersionRunStatusFilter)
	result = cronCall(t, bound, "cron_runs", map[string]any{"since": "2000-01-01T00:00:00Z"})
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "daemon does not support cron run filters")
}

// Project job reads retain the existing response keys even when unset.
func TestCronFleetMCPProjectJobsEmptyFields(t *testing.T) {
	f := newCronFixture(t)
	out := cronOK(t, f.session, "cron_jobs", map[string]any{})
	require.Contains(t, out, "passovers")
	require.Contains(t, out, "project_pause")
	require.Nil(t, out["project_pause"])
	schema := cronOutputSchema[CronJobsOutput]("kata.cron_jobs")
	require.Contains(t, schema.Required, "passovers")
	require.Contains(t, schema.Required, "project_pause")
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	require.NoError(t, resolved.Validate(out))
}

// Project run filters accept whitespace and repeated alternatives.
func TestCronFleetMCPProjectRunFiltersTrimAndDeduplicate(t *testing.T) {
	f := newCronFixture(t)
	seedCronFleetRuns(t, f, f.project)
	out := cronOK(t, f.session, "cron_runs", map[string]any{
		"status":         []string{" failed ", "failed"},
		"executor_label": []string{"executor-a", "executor-a"},
		"teammate":       []string{" runner-a ", "runner-a"},
	})
	require.Len(t, out["runs"].([]any), 1)
	filters := out["filters"].(map[string]any)
	require.Equal(t, []any{"failed"}, filters["status"])
	require.Equal(t, []any{"executor-a"}, filters["executor_label"])
	require.Equal(t, []any{"runner-a"}, filters["teammate"])
	query, err := cronRunFilters(CronRunsInput{IssueUID: []string{" 01ARZ3NDEKTSV4RRFFQ69G5FA0 ", "01ARZ3NDEKTSV4RRFFQ69G5FA0"}})
	require.NoError(t, err)
	require.Equal(t, []string{"01ARZ3NDEKTSV4RRFFQ69G5FA0"}, query.IssueUIDs)
}
