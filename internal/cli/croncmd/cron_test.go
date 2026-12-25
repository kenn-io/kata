package croncmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func cronCLIUID(t *testing.T) string {
	t.Helper()
	value, err := uid.New()
	require.NoError(t, err)
	return value
}
func cronCLIFile(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "request.json")
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	return file
}
func executeCronCLI(t *testing.T, base string, stdin io.Reader, args ...string) (string, string, error) {
	return executeCronCLIMode(t, base, stdin, true, true, args...)
}
func executeCronCLIWithoutJSON(t *testing.T, base string, stdin io.Reader, args ...string) (string, string, error) {
	return executeCronCLIMode(t, base, stdin, false, true, args...)
}
func executeCronCLIMode(t *testing.T, base string, stdin io.Reader, jsonOutput, bound bool, args ...string) (string, string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	command := clitest.NewRootCmd()
	var out, diagnostic bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&diagnostic)
	command.SetIn(stdin)
	command.SetContext(clitest.ContextWithBaseURL(t.Context(), base))
	var rootArgs []string
	if bound {
		rootArgs = []string{"--project", "spoke-project"}
	}
	if jsonOutput {
		rootArgs = append(rootArgs, "--json")
	}
	command.SetArgs(append(append(rootArgs, "cron"), args...))
	err := command.Execute()
	return out.String(), diagnostic.String(), err
}

func TestCronCLIWorkflowMutationHelpOmitsHubFallback(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete", "restore"} {
		t.Run(operation, func(t *testing.T) {
			out, _, err := executeCronCLI(t, "http://daemon.example", nil, "workflow", operation, "--help")
			require.NoError(t, err)
			require.NotContains(t, out, "--daemon <hub-name>")
		})
	}
}
func cronCLIJob(_ *testing.T) api.PutCronJobBody {
	return api.PutCronJobBody{Name: "Inspect", Definition: api.CronJobDefinition{Version: 1, Kind: "job", Enabled: false, Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Inspect the workspace"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Inspection"}, Overlap: "forbid", Catchup: "all", Options: api.JSONRawObject(`{"limit":9007199254740993}`)}}
}

func TestCronCLIDefinitionsPreserveOpaqueNumbers(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	jobUID := cronCLIUID(t)
	input := cronCLIJob(t)
	file := cronCLIFile(t, input)
	out, _, err := executeCronCLI(t, env.URL, nil, "job", "create", "--uid", strings.ToLower(jobUID), "--file", file)
	require.NoError(t, err)
	require.Contains(t, out, "9007199254740993")
	var created struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	require.Equal(t, jobUID, created.Job.UID)
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "list")
	require.NoError(t, err)
	require.Contains(t, out, jobUID)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", jobUID, "--file", file)
	require.Error(t, err, "a stable create retry must expose 409 rather than classify every conflict as success")
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "show", jobUID)
	require.NoError(t, err)
	require.Contains(t, out, "9007199254740993")
}

func TestCronCLIDefinitionRevisionAndWorkflowCRUD(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	workflowUID := cronCLIUID(t)
	input := api.PutCronWorkflowBody{Name: "Inspection", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}}
	file := cronCLIFile(t, input)
	out, _, err := executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", workflowUID, "--file", file)
	require.NoError(t, err)
	var created struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	input.Name = "Updated inspection"
	input.ExpectedEventUID = created.Workflow.DefinitionEventUID
	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "update", workflowUID, "--file", cronCLIFile(t, input))
	require.NoError(t, err)
	var updated struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &updated))
	_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "delete", workflowUID, "--expected-event-uid", created.Workflow.DefinitionEventUID)
	require.Error(t, err)
	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "delete", workflowUID, "--expected-event-uid", updated.Workflow.DefinitionEventUID)
	require.NoError(t, err)
	var deleted struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &deleted))
	require.NotNil(t, deleted.Workflow.DeletedAt)
	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "list", "--include-deleted")
	require.NoError(t, err)
	require.Contains(t, out, workflowUID)
	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "restore", workflowUID, "--expected-event-uid", deleted.Workflow.DefinitionEventUID)
	require.NoError(t, err)
	var restored struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &restored))
	require.Nil(t, restored.Workflow.DeletedAt)
}

func TestCronCLIRejectsInvalidInputBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		args []string
		body string
		want string
	}{
		{[]string{"job", "create", "--file", "-"}, `{"operator":true}`, "unknown"},
		{[]string{"job", "resume", "01J00000000000000000000001", "--discard-missed", "--file", "-"}, `null`, "cron request must be a JSON object"},

		{[]string{"job", "create", "--file", "-"}, `{"actor":"one","actor":"two"}`, "duplicate"},
		{[]string{"job", "update", "01J00000000000000000000001", "--file", "-"}, `{"name":"Inspection"}`, "expected_event_uid"},
		{[]string{"run", "list", "--limit", "101"}, ``, "limit"},
		{[]string{"run", "list", "--before-uid", "bad"}, ``, "ULID"},
		{[]string{"job", "create", "--uid", "bad", "--file", "-"}, `{}`, "ULID"},
	} {
		t.Run(tc.want+strings.Join(tc.args, "-"), func(t *testing.T) {
			_, _, err := executeCronCLI(t, "http://127.0.0.1:1", strings.NewReader(tc.body), tc.args...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCronCLIStableCreateAfterAcceptedResponseLoss(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	var lost atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := http.NewRequestWithContext(r.Context(), r.Method, env.URL+r.URL.RequestURI(), r.Body) //nolint:gosec // Destination is the owned test server; only its relative request path varies.
		require.NoError(t, err)
		request.Header = r.Header.Clone()
		response, err := env.HTTP.Do(request) //nolint:gosec // Destination is the owned test server; only its relative request path varies.
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		if r.Method == http.MethodPut && lost.CompareAndSwap(false, true) {
			require.Equal(t, 200, response.StatusCode, string(raw))
			connection, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			require.NoError(t, connection.Close())
			return
		}
		maps.Copy(w.Header(), response.Header)
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(raw)
	}))
	defer proxy.Close()
	input := cronCLIJob(t)
	file := cronCLIFile(t, input)
	_, diagnostic, err := executeCronCLI(t, proxy.URL, nil, "job", "create", "--file", file)
	require.Error(t, err)
	require.True(t, lost.Load())
	words := strings.Fields(diagnostic)
	require.GreaterOrEqual(t, len(words), 3)
	require.Equal(t, "Definition", words[0])
	retained := words[2]
	require.True(t, uid.Valid(retained))
	_, _, err = executeCronCLI(t, proxy.URL, nil, "job", "create", "--uid", retained, "--file", file)
	require.Error(t, err)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before+1, after, "retry must not emit another definition")
	values, err := env.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: project.ID, IncludeDeleted: true})
	require.NoError(t, err)
	require.Len(t, values, 1)
	require.Equal(t, retained, values[0].UID)
	out, _, err := executeCronCLI(t, proxy.URL, nil, "job", "show", retained)
	require.NoError(t, err)
	var readback struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &readback))
	require.Equal(t, input.Name, readback.Job.Name)
	require.Equal(t, input.Definition, readback.Job.Definition)
	input.Name = "Later conflicting edit"
	input.ExpectedEventUID = readback.Job.DefinitionEventUID
	out, _, err = executeCronCLI(t, proxy.URL, nil, "job", "update", retained, "--file", cronCLIFile(t, input))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &readback))
	_, _, err = executeCronCLI(t, proxy.URL, nil, "job", "create", "--uid", retained, "--file", file)
	require.Error(t, err, "a conflicting later definition is not successful import recovery")
	out, _, err = executeCronCLI(t, proxy.URL, nil, "job", "show", retained)
	require.NoError(t, err)
	require.Contains(t, out, input.Name)
	_, _, err = executeCronCLI(t, proxy.URL, nil, "job", "delete", retained, "--expected-event-uid", readback.Job.DefinitionEventUID)
	require.NoError(t, err)
	_, _, err = executeCronCLI(t, proxy.URL, nil, "job", "create", "--uid", retained, "--file", file)
	require.Error(t, err, "a tombstone is not successful import recovery")
	out, _, err = executeCronCLI(t, proxy.URL, nil, "job", "show", retained)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &readback))
	require.NotNil(t, readback.Job.DeletedAt)
}

func TestCronCLIJobMutationWaitsForForwardingBudget(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	// Shrink the ordinary request budget so a short delay outlasts it.
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	var mutation atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects" {
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
			return
		}
		if r.URL.Path == "/api/v1/projects/7" {
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
			return
		}
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/cron/jobs/") {
			mutation.Store(true)
			timer := time.NewTimer(300 * time.Millisecond) //nolint:kennlint // deadlinetest: absence window; the fake holds the response past the 100ms KATA_HTTP_TIMEOUT, so only the long-running mutation client waits for it
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `{"job":{"uid":"01J00000000000000000000001","definition_event_uid":"01J00000000000000000000002"}}`)
			return
		}
		t.Errorf("unexpected cron CLI request %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(server.Close)

	file := cronCLIFile(t, cronCLIJob(t))
	_, _, err := executeCronCLI(t, server.URL, nil, "job", "create", "--uid", strings.ToLower(cronCLIUID(t)), "--file", file)
	require.NoError(t, err)
	require.True(t, mutation.Load(), "job mutation must reach the daemon")
}

func TestCronCLICapabilitiesEmptyProject(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	before, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	out, _, err := executeCronCLI(t, env.URL, nil, "capabilities")
	require.NoError(t, err)
	require.Contains(t, out, `"cron_v1"`)
	require.Contains(t, out, `"cli_features":["cron_run_summary_v2","cron_run_sessions_v1"]`)
	require.Contains(t, out, project.UID)
	var capabilities map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &capabilities))
	require.Equal(t, map[string]any{"replica": false, "mode": "all", "source": "local"}, capabilities["execution"])
	after, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	for _, table := range []string{"cron_jobs", "cron_workflows", "cron_runs"} {
		var count int
		require.NoError(t, env.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count)
	}
}
func TestCronCLICapabilitiesRejectsIssueScopedCredential(t *testing.T) {
	env := testenv.New(t, testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Delegated work", Author: "coordinator"})
	require.NoError(t, err)
	expiry := time.Now().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "scoped-reader-token", Actor: "reader", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "scoped-reader-token")
	out, _, err := executeCronCLI(t, env.URL, nil, "capabilities")
	require.Error(t, err)
	require.Empty(t, out)
}

func TestCronCLICapabilitiesAdvertisementsAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		status       int
		want         []string
	}{
		{"native", "cron_v1", 200, []string{"cron_v1"}},
		{"absent", "", 200, []string{}},
		{"unknown", "future_v2", 200, []string{"future_v2"}},
		{"csv", "future_v2, cron_v1", 200, []string{"future_v2", "cron_v1"}},
		{"unauthorized", "cron_v1", 401, nil},
		{"forbidden", "cron_v1", 403, nil},
		{"unsupported", "cron_v1", 404, nil},
		{"unavailable", "cron_v1", 503, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/projects" {
					_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`) // The owned HTTP fixture may be closed by transport-failure tests.
					return
				}
				if r.URL.Path == "/api/v1/projects/7" {
					_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`) // The owned HTTP fixture may be closed by transport-failure tests.
					return
				}
				require.Equal(t, "/api/v1/projects/7/cron/capabilities", r.URL.Path)
				w.Header().Set(feddb.EventFeaturesHeader, tc.header)
				w.WriteHeader(tc.status)
				if tc.status != 200 {
					_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"discovery refused"}}`) // The owned HTTP fixture may be closed by transport-failure tests.
					return
				}
				_, _ = io.WriteString(w, `{"project_uid":"01J00000000000000000000001","event_features":["misleading_body_feature"],"opaque":{"counter":9007199254740993}}`) // The owned HTTP fixture may be closed by transport-failure tests.
			}))
			defer server.Close()
			out, _, err := executeCronCLI(t, server.URL, nil, "capabilities")
			if tc.status != 200 {
				require.Error(t, err)
				require.Empty(t, out)
				return
			}
			require.NoError(t, err)
			var response struct {
				Features []string       `json:"event_features"`
				Opaque   jsontext.Value `json:"opaque"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &response))
			require.NotNil(t, response.Features)
			require.Equal(t, tc.want, response.Features)
			require.Equal(t, `{"counter":9007199254740993}`, string(response.Opaque))
		})
	}
}
func TestCronCLICapabilitiesTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects" {
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`) // The owned HTTP fixture may be closed by transport-failure tests.
			return
		}
		if r.URL.Path == "/api/v1/projects/7" {
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`) // The owned HTTP fixture may be closed by transport-failure tests.
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}))
	defer server.Close()
	out, _, err := executeCronCLI(t, server.URL, nil, "capabilities")
	require.Error(t, err)
	require.Empty(t, out)
}

func TestCronCLIIndependentRunObservations(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	definition := cronCLIJob(t).Definition.Native()
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: definition, Actor: "worker"})
	require.NoError(t, err)
	occurrence := "daily:2026-10-06"
	body := api.ObserveCronRunBody{JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, OccurrenceKey: &occurrence, Status: "running", Summary: cron.Summary{Version: 1}}
	ids := []string{cronCLIUID(t), cronCLIUID(t)}
	for _, id := range ids {
		for attempt := range 2 {
			raw, _, err := executeCronCLI(t, env.URL, strings.NewReader(string(mustCronJSON(t, body))), "run", "observe", id, "--json-input", "-")
			require.NoError(t, err)
			var result struct {
				Run      api.CronRun `json:"run"`
				Replayed bool        `json:"replayed"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &result))
			require.Equal(t, id, result.Run.UID)
			require.Equal(t, attempt == 1, result.Replayed)
		}
	}
	raw, _, err := executeCronCLI(t, env.URL, nil, "run", "list", "--limit", "1")
	require.NoError(t, err)
	require.Contains(t, raw, "next_before_uid")
	other, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Other", Definition: definition, Actor: "worker"})
	require.NoError(t, err)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: cronCLIUID(t), JobUID: &other.UID, DefinitionEventUID: &other.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	runs, err := env.DB.ListCronRuns(t.Context(), db.CronRunList{ProjectID: project.ID})
	require.NoError(t, err)
	require.Len(t, runs, 3)
	raw, _, err = executeCronCLI(t, env.URL, nil, "run", "list", "--job-uid", strings.ToLower(job.UID))
	require.NoError(t, err)
	var page struct {
		Runs []api.CronRun `json:"runs"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &page))
	listed := []string{}
	for _, run := range page.Runs {
		listed = append(listed, run.UID)
	}
	require.ElementsMatch(t, ids, listed, "--job-uid lists only that job's runs")
}
func mustCronJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

func TestCronCLIObservationTeammateSelection(t *testing.T) {
	for _, tc := range []struct {
		name, env, body string
		flag            []string
		want            string
		invalid         bool
	}{
		{name: "flag", flag: []string{"--teammate", "adapter"}, want: "adapter"},
		{name: "environment", env: "adapter", want: "adapter"},
		{name: "empty flag suppresses environment", env: "adapter", flag: []string{"--teammate", ""}},
		{name: "frozen body ignores environment", env: "another", body: `"frozen"`, want: "frozen"},
		{name: "frozen null ignores environment", env: "another", body: `null`},
		{name: "matching flag", env: "another", body: `"frozen"`, flag: []string{"--teammate", "frozen"}, want: "frozen"},
		{name: "matching empty flag", env: "another", body: `null`, flag: []string{"--teammate", ""}},
		{name: "conflicting flag", body: `"frozen"`, flag: []string{"--teammate", "another"}, invalid: true},
		{name: "empty flag conflicts with frozen body", body: `"frozen"`, flag: []string{"--teammate", ""}, invalid: true},
		{name: "flag conflicts with frozen null", body: `null`, flag: []string{"--teammate", "adapter"}, invalid: true},
		{name: "empty body retains bounds", env: "adapter", body: `""`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_AUTHOR", "worker")
			t.Setenv("KATA_TEAMMATE", tc.env)
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: cronCLIJob(t).Definition.Native(), Actor: "worker"})
			require.NoError(t, err)
			fields := map[string]jsontext.Value{}
			require.NoError(t, json.Unmarshal(mustCronJSON(t, api.ObserveCronRunBody{JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}}), &fields))
			if tc.body != "" {
				fields["teammate"] = []byte(tc.body)
			}
			id := cronCLIUID(t)
			args := append([]string{"run", "observe", id, "--json-input", "-"}, tc.flag...)
			out, _, err := executeCronCLI(t, env.URL, strings.NewReader(string(mustCronJSON(t, fields))), args...)
			if tc.invalid {
				require.Error(t, err)
				_, err := env.DB.CronRun(t.Context(), project.ID, id)
				require.ErrorIs(t, err, db.ErrNotFound, "conflicting identity cannot write")
				return
			}
			require.NoError(t, err)
			var observed struct {
				Run      api.CronRun `json:"run"`
				Replayed bool        `json:"replayed"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &observed))
			if tc.want == "" {
				require.Nil(t, observed.Run.Teammate)
				fields["teammate"] = []byte(`null`)
			} else {
				require.Equal(t, &tc.want, observed.Run.Teammate)
				fields["teammate"] = mustCronJSON(t, tc.want)
			}
			cursor, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			t.Setenv("KATA_TEAMMATE", "changed-environment")
			out, _, err = executeCronCLI(t, env.URL, strings.NewReader(string(mustCronJSON(t, fields))), "run", "observe", id, "--json-input", "-")
			require.NoError(t, err, "retry uses frozen attribution")
			require.NoError(t, json.Unmarshal([]byte(out), &observed))
			require.True(t, observed.Replayed)
			after, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, cursor, after, "retry emits no event")
		})
	}
}

type cronCLIState struct {
	maxEventID int64
	jobs       []db.CronJob
	workflows  []db.CronWorkflow
	runs       []db.CronRunView
}

func readCronCLIState(t *testing.T, store db.Storage, projectID int64) cronCLIState {
	t.Helper()
	var state cronCLIState
	var err error
	state.maxEventID, err = store.MaxEventID(t.Context())
	require.NoError(t, err)
	state.jobs, err = store.ListCronJobs(t.Context(), db.CronList{ProjectID: projectID, IncludeDeleted: true})
	require.NoError(t, err)
	state.workflows, err = store.ListCronWorkflows(t.Context(), db.CronList{ProjectID: projectID, IncludeDeleted: true})
	require.NoError(t, err)
	state.runs, err = store.ListCronRuns(t.Context(), db.CronRunList{ProjectID: projectID})
	require.NoError(t, err)
	return state
}

// Malformed CLI requests fail as validation errors before they reach the
// daemon, so no cron definition, run or event is written.
func TestCronCLIRequestValidationLeavesStateUnchanged(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: cronCLIJob(t).Definition.Native(), Actor: "worker"})
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Recurring review", Author: "worker"})
	require.NoError(t, err)
	impossible := cronCLIRecurringJob(t)
	impossible.Definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 0 30 2 *"}
	impossible.Definition.Issue.ParentUID = parent.UID
	createWithEvent := cronCLIJob(t)
	createWithEvent.ExpectedEventUID = job.DefinitionEventUID
	observe := api.ObserveCronRunBody{JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "running", Summary: cron.Summary{Version: 1}}
	numericTeammate := map[string]jsontext.Value{}
	require.NoError(t, json.Unmarshal(mustCronJSON(t, observe), &numericTeammate))
	numericTeammate["teammate"] = []byte(`5`)
	runUID := cronCLIUID(t)
	for _, tc := range []struct {
		name string
		args []string
		body string
		want string
	}{
		{
			name: "schedule that never fires",
			args: []string{"job", "create", "--file", "-"},
			body: string(mustCronJSON(t, impossible)),
			want: "never fires",
		},
		{
			name: "create with expected event",
			args: []string{"job", "create", "--file", "-"},
			body: string(mustCronJSON(t, createWithEvent)),
			want: "create requires absent expected_event_uid",
		},
		{
			name: "body and flag events differ",
			args: []string{"job", "delete", job.UID, "--expected-event-uid", job.DefinitionEventUID, "--file", "-"},
			body: `{"expected_event_uid":"` + cronCLIUID(t) + `"}`,
			want: "expected_event_uid in body and flag must match",
		},
		{
			name: "body actor differs from --as",
			args: []string{"--as", "other", "job", "delete", job.UID, "--expected-event-uid", job.DefinitionEventUID, "--file", "-"},
			body: `{"actor":"worker"}`,
			want: "body actor and --as must match",
		},
		{name: "definition without file", args: []string{"job", "create"}, want: "--file is required"},
		{name: "observation without input", args: []string{"run", "observe", runUID}, want: "--json-input is required"},
		{
			name: "oversized definition",
			args: []string{"job", "create", "--file", "-"},
			body: strings.Repeat(" ", 1<<20+1),
			want: "cron request exceeds its byte limit",
		},
		{
			name: "oversized observation",
			args: []string{"run", "observe", runUID, "--json-input", "-"},
			body: strings.Repeat(" ", db.CronObservationLimit+1),
			want: "cron request exceeds its byte limit",
		},
		{
			name: "numeric teammate with flag",
			args: []string{"run", "observe", runUID, "--json-input", "-", "--teammate", "adapter"},
			body: string(mustCronJSON(t, numericTeammate)),
			want: "invalid cron request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := readCronCLIState(t, env.DB, project.ID)
			out, _, err := executeCronCLI(t, env.URL, strings.NewReader(tc.body), tc.args...)
			var cliErr *cli.Error
			require.ErrorAs(t, err, &cliErr)
			require.Equal(t, cli.KindValidation, cliErr.Kind)
			require.Equal(t, cli.ExitValidation, cliErr.ExitCode)
			require.Contains(t, cliErr.Message, tc.want)
			require.Empty(t, out)
			require.Equal(t, before, readCronCLIState(t, env.DB, project.ID))
		})
	}
}

// The parent-ref contract is a CLI convenience; stored definitions remain UID-only.
func cronCLIRecurringJob(t *testing.T) api.PutCronJobBody {
	t.Helper()
	input := cronCLIJob(t)
	input.Definition.Trigger = cron.Trigger{Kind: "interval", IntervalSeconds: 7200}
	input.Definition.Action = cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}
	input.Definition.Overlap = "allow"
	input.Definition.Options = nil
	return input
}

func executeCronParentCLI(t *testing.T, base, workspace, project string, input any, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	root := clitest.NewRootCmd()
	var out, diagnostics bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&diagnostics)
	root.SetContext(clitest.ContextWithBaseURL(t.Context(), base))
	global := []string{"--workspace", workspace, "--json"}
	if project != "" {
		global = append(global, "--project", project)
	}
	args = append(args, "--file", cronCLIFile(t, input))
	root.SetArgs(append(append(global, "cron", "job"), args...))
	err := root.Execute()
	return out.String(), err
}

func TestCronCLIParentRefs(t *testing.T) {
	for _, tc := range []struct {
		name, form, project, body string
		binding                   bool
	}{
		{name: "bare short", form: "short", project: "spoke-project"},
		{name: "qualified", form: "qualified", project: "spoke-project"},
		{name: "full UID", form: "uid", project: "spoke-project"},
		{name: "matching body", form: "short", project: "spoke-project", body: "same"},
		{name: "unbound workspace", form: "qualified"},
		{name: "workspace binding", form: "short", binding: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_AUTHOR", "worker")
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Ongoing review", Author: "worker"})
			require.NoError(t, err)
			workspace := t.TempDir()
			if tc.binding {
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0o600))
			}
			ref := parent.ShortID
			if tc.form == "qualified" {
				ref = "spoke-project#" + ref
			}
			if tc.form == "uid" {
				ref = parent.UID
			}
			input := cronCLIRecurringJob(t)
			if tc.body == "same" {
				input.Definition.Issue.ParentUID = parent.UID
			}
			jobUID := cronCLIUID(t)
			_, err = executeCronParentCLI(t, env.URL, workspace, tc.project, input, "create", "--uid", jobUID, "--parent", ref)
			require.NoError(t, err)
			stored, err := env.DB.CronJob(t.Context(), project.ID, jobUID)
			require.NoError(t, err)
			require.Equal(t, parent.UID, stored.Definition.Issue.ParentUID)
		})
	}
}

func TestCronCLIParentValidation(t *testing.T) {
	for _, tc := range []string{"conflicting UID", "empty body UID", "missing issue", "existing issue", "execute job", "unknown ref", "project mismatch", "workspace mismatch", "empty ref"} {
		t.Run(tc, func(t *testing.T) {
			t.Setenv("KATA_AUTHOR", "worker")
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			_, err = env.DB.CreateProject(t.Context(), "hub-project")
			require.NoError(t, err)
			parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Ongoing review", Author: "worker"})
			require.NoError(t, err)
			var writes atomic.Int64
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && strings.Contains(r.URL.Path, "/cron/") {
					writes.Add(1)
				}
				request, err := http.NewRequestWithContext(r.Context(), r.Method, env.URL+r.URL.RequestURI(), r.Body) //nolint:gosec // Only the relative path varies; the origin is the owned test daemon.
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				request.Header = r.Header.Clone()
				response, err := env.HTTP.Do(request) //nolint:gosec // Requests only reach the owned test daemon.
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				defer func() { _ = response.Body.Close() }()
				maps.Copy(w.Header(), response.Header)
				w.WriteHeader(response.StatusCode)
				_, _ = io.Copy(w, response.Body)
			}))
			defer proxy.Close()
			input := cronCLIRecurringJob(t)
			ref, selected, workspace := parent.ShortID, "spoke-project", t.TempDir()
			want := []string{}
			switch tc {
			case "conflicting UID":
				input.Definition.Issue.ParentUID = cronCLIUID(t)
				want = []string{input.Definition.Issue.ParentUID, parent.UID}
			case "empty body UID":
				want = []string{"parent_uid", parent.UID}
			case "missing issue":
				input.Definition.Issue = nil
				want = []string{"--parent", "definition.issue", "per-run"}
			case "existing issue":
				input.Definition.Issue.Kind = "existing"
				want = []string{"--parent", "definition.issue", "per-run"}
			case "execute job":
				input.Definition.Action = cron.Action{Kind: "execute", Prompt: "Inspect"}
				want = []string{"parent binding", "native recurring issues"}
			case "unknown ref":
				ref = cronCLIUID(t)
			case "project mismatch":
				selected = "hub-project"
				ref = "spoke-project#" + ref
				want = []string{"hub-project", "spoke-project"}
			case "workspace mismatch":
				selected = ""
				ref = "spoke-project#" + ref
				want = []string{"hub-project", "spoke-project"}
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"hub-project\"\n"), 0o600))
			case "empty ref":
				ref = ""
				want = []string{"--parent", "empty"}
			}
			var request any = input
			if tc == "empty body UID" {
				var fields map[string]any
				require.NoError(t, json.Unmarshal(mustCronJSON(t, input), &fields))
				fields["definition"].(map[string]any)["issue"].(map[string]any)["parent_uid"] = ""
				request = fields
			}
			_, err = executeCronParentCLI(t, proxy.URL, workspace, selected, request, "create", "--parent", ref)
			require.Error(t, err)
			var cliErr *cli.Error
			require.ErrorAs(t, err, &cliErr)
			if tc == "unknown ref" {
				require.Equal(t, cli.KindNotFound, cliErr.Kind)
			} else {
				require.Equal(t, cli.KindValidation, cliErr.Kind)
			}
			for _, message := range want {
				require.Contains(t, err.Error(), message)
			}
			if tc == "execute job" {
				require.EqualValues(t, 1, writes.Load(), "the hub owns action validation")
			} else {
				require.Zero(t, writes.Load(), "invalid parent must not send a mutation")
			}
		})
	}
}

func TestCronCLIParentUpdateKeepsBindingProtections(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	parents := []db.Issue{}
	for range 2 {
		parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Ongoing review", Author: "worker"})
		require.NoError(t, err)
		parents = append(parents, parent)
	}
	input := cronCLIRecurringJob(t)
	jobUID, workspace := cronCLIUID(t), t.TempDir()
	_, err = executeCronParentCLI(t, env.URL, workspace, "spoke-project", input, "create", "--uid", jobUID, "--parent", parents[0].ShortID)
	require.NoError(t, err)
	job, err := env.DB.CronJob(t.Context(), project.ID, jobUID)
	require.NoError(t, err)
	input.Name = "Updated review"
	_, err = executeCronParentCLI(t, env.URL, workspace, "spoke-project", input, "update", jobUID, "--expected-event-uid", job.DefinitionEventUID, "--parent", parents[0].UID)
	require.NoError(t, err)
	job, err = env.DB.CronJob(t.Context(), project.ID, jobUID)
	require.NoError(t, err)
	_, err = executeCronParentCLI(t, env.URL, workspace, "spoke-project", input, "update", jobUID, "--expected-event-uid", job.DefinitionEventUID, "--parent", parents[1].ShortID)
	require.ErrorContains(t, err, "immutable")
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "delete", jobUID, "--expected-event-uid", job.DefinitionEventUID)
	require.NoError(t, err)
	deleted, err := env.DB.CronJob(t.Context(), project.ID, jobUID)
	require.NoError(t, err)
	_, err = executeCronParentCLI(t, env.URL, workspace, "spoke-project", input, "update", jobUID, "--expected-event-uid", deleted.DefinitionEventUID, "--parent", parents[1].ShortID)
	require.ErrorContains(t, err, "immutable")
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "restore", jobUID, "--expected-event-uid", deleted.DefinitionEventUID)
	require.NoError(t, err)
	stored, err := env.DB.CronJob(t.Context(), project.ID, jobUID)
	require.NoError(t, err)
	require.Equal(t, parents[0].UID, stored.Definition.Issue.ParentUID)
}
func TestCronCLIJobInputs(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	jobUID := cronCLIUID(t)
	input := cronCLIJob(t)
	input.Definition.Options = api.JSONRawObject(`{"inputs":{"dry_run":{"type":"bool"}}}`)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", jobUID, "--file", cronCLIFile(t, input))
	require.NoError(t, err)
	out, _, err := executeCronCLI(t, env.URL, nil, "job", "inputs", jobUID)
	require.NoError(t, err)
	var resolved struct {
		DeclaredBy string `json:"declared_by"`
		JobUID     string `json:"job_uid"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resolved))
	require.Equal(t, "job", resolved.DeclaredBy)
	require.Equal(t, jobUID, resolved.JobUID)
}

func TestCronCLIJobInputsRequiresAPI076(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.75.0"}`))
			return
		}
		t.Errorf("unexpected request: %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	_, _, err := executeCronCLI(t, server.URL, nil, "job", "inputs", "01J00000000000000000000010")
	require.ErrorContains(t, err, "requires daemon API 0.76.0 or newer")
}

func TestCronCLIRunListStatus(t *testing.T) {

	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: cronCLIJob(t).Definition.Native(), Actor: "worker"})
	require.NoError(t, err)
	ended := time.Now().UTC()
	skipped, other := cronCLIUID(t), cronCLIUID(t)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: skipped, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "skipped", EndedAt: &ended, Summary: cron.Summary{Version: 1, Message: "reason: overlap"}})
	require.NoError(t, err)
	_, err = env.DB.ObserveCronRun(t.Context(), db.ObserveCronRun{ProjectID: project.ID, UID: other, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", StartedAt: &ended, Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	raw, _, err := executeCronCLI(t, env.URL, nil, "run", "list", "--status", "skipped")
	require.NoError(t, err)
	var page struct {
		Runs []api.CronRun `json:"runs"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &page))
	require.Len(t, page.Runs, 1)
	require.Equal(t, skipped, page.Runs[0].UID)

	list := func(args ...string) []string {
		t.Helper()
		raw, _, err := executeCronCLI(t, env.URL, nil, append([]string{"run", "list"}, args...)...)
		require.NoError(t, err)
		var page struct {
			Runs []api.CronRun `json:"runs"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &page))
		ids := []string{}
		for _, run := range page.Runs {
			ids = append(ids, run.UID)
		}
		return ids
	}
	newestFirst := []string{other, skipped}
	require.Equal(t, newestFirst, list("--status", "skipped", "--status", "running"))
	require.Equal(t, newestFirst, list("--status", "skipped,running", "--job-uid", job.UID))
	require.Equal(t, []string{skipped}, list("--status", "skipped,running", "--job-uid", job.UID, "--before-uid", other))
	require.Equal(t, []string{skipped}, list("--status", "skipped,skipped,skipped,skipped,skipped,skipped,skipped"))
	require.Empty(t, list("--status", "failed,cancelled", "--job-uid", job.UID))

	_, _, err = executeCronCLI(t, env.URL, nil, "run", "list", "--status", "skipped,bogus")
	require.ErrorContains(t, err, `--status "bogus" must be one of`)
}

func TestCronCLIRunListStatusRequiresAPI092(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.91.0"}`))
			return
		}
		t.Errorf("unexpected request: %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	_, _, err := executeCronCLI(t, server.URL, nil, "run", "list", "--status", "skipped")
	require.ErrorContains(t, err, "requires daemon API 0.92.0 or newer")

}

func TestCronRunStatsCLI(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	raw, _, err := executeCronCLI(t, env.URL, nil, "run", "stats", "--since", "2d", "--until", "2026-11-01T00:00:00Z", "--bucket", "day")
	require.NoError(t, err)
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &result))
	window := result["window"].(map[string]any)
	require.Equal(t, "2026-10-30T00:00:00Z", window["since"])
	require.Equal(t, "2026-11-01T00:00:00Z", window["until"])
}

func TestCronRunStatsRequiresAPIVersion(t *testing.T) {
	var statsCalls atomic.Int32
	var healthCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			healthCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.88.0"}`))
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"example-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}]}`))
		case "/api/v1/projects/1":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}}`))
		case "/api/v1/projects/1/cron/runs/stats":
			statsCalls.Add(1)
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--project", "example-project", "cron", "run", "stats")
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	require.Equal(t, "daemon_api_too_old", cliErr.Code)
	require.EqualValues(t, 1, healthCalls.Load())
	require.Zero(t, statsCalls.Load())
}

func TestCronCLIRunObserveSessionsRequiresAPI097(t *testing.T) {
	var observeCalls atomic.Int32
	var healthCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			healthCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.96.0"}`))
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"spoke-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}]}`))
		case "/api/v1/projects/1":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}}`))
		default:
			observeCalls.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	body := []byte(`{"job_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","definition_event_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","actor":"worker","status":"running","expected_revision":0,"summary":{"version":1,"sessions_incomplete":true}}`)
	_, _, err := executeCronCLI(t, server.URL, bytes.NewReader(body), "run", "observe", "01ARZ3NDEKTSV4RRFFQ69G5FAC", "--json-input", "-")
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	require.Equal(t, "daemon_api_too_old", cliErr.Code)
	require.EqualValues(t, 1, healthCalls.Load())
	require.Zero(t, observeCalls.Load())
}

func TestCronCLIRunObserveStructuredSummaryRequiresAPI0102(t *testing.T) {
	var observeCalls atomic.Int32
	var healthCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			healthCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.101.0"}`))
		case "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"spoke-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}]}`))
		case "/api/v1/projects/1":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"spoke-project","uid":"01HAAAAAAAAAAAAAAAAAAAAAAA"}}`))
		default:
			observeCalls.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	body := []byte(`{"job_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAA","definition_event_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAB","actor":"worker","status":"failed","expected_revision":0,"summary":{"version":1,"reason":"agent_quota"}}`)
	_, _, err := executeCronCLI(t, server.URL, bytes.NewReader(body), "run", "observe", "01ARZ3NDEKTSV4RRFFQ69G5FAC", "--json-input", "-")
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	require.Equal(t, "daemon_api_too_old", cliErr.Code)
	require.EqualValues(t, 1, healthCalls.Load())
	require.Zero(t, observeCalls.Load())
}

func TestCronRunStatsRejectsEmptyFilters(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	for _, flag := range []string{"--job-uid", "--workflow-uid"} {
		t.Run(flag, func(t *testing.T) {
			_, _, err := executeCronCLI(t, server.URL, nil, "run", "stats", flag, "")
			require.ErrorContains(t, err, flag+" must not be empty")
			require.Zero(t, calls.Load())
		})
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "bad since", args: []string{"run", "stats", "--since", "garbage"}, want: "invalid time spec"},
		{name: "bad until", args: []string{"run", "stats", "--since", "2d", "--until", "bad"}, want: "invalid until"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := executeCronCLI(t, server.URL, nil, tc.args...)
			require.ErrorContains(t, err, tc.want)
			require.Zero(t, calls.Load())
		})
	}
}

func TestCronCLIArgvWorkflowRoundTripAndValidation(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "worker")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	wfUID := cronCLIUID(t)
	wantArgv := []string{"/usr/bin/env", "", "  spaces  ", "$(whoami)", "line1\nline2"}
	file := cronCLIFile(t, map[string]any{
		"name": "Literal CLI",
		"definition": map[string]any{
			"version": 1,
			"steps":   []map[string]any{{"key": "run", "kind": "argv", "argv": wantArgv}},
		},
	})
	out, _, err := executeCronCLI(t, env.URL, nil, "workflow", "validate", "--file", file)
	require.NoError(t, err)
	var vr api.CronValidationResult
	require.NoError(t, json.Unmarshal([]byte(out), &vr))
	require.True(t, vr.Valid, "%s", out)

	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", wfUID, "--file", file)
	require.NoError(t, err)
	var created struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	require.Equal(t, wantArgv, created.Workflow.Definition.Steps[0].Argv)

	out, _, err = executeCronCLI(t, env.URL, nil, "workflow", "show", wfUID)
	require.NoError(t, err)
	var shown struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &shown))
	require.Equal(t, wantArgv, shown.Workflow.Definition.Steps[0].Argv)

	// Invalid argv shapes are rejected and save nothing.
	for _, raw := range []string{
		`{"name":"Bad","definition":{"version":1,"steps":[{"key":"run","kind":"argv","argv":["echo",null]}]}}`,
		`{"name":"Bad","definition":{"version":1,"steps":[{"key":"run","kind":"command","command":"true","argv":["true"]}]}}`,
	} {
		badFile := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(badFile, []byte(raw), 0o600))
		badUID := cronCLIUID(t)
		_, _, err := executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", badUID, "--file", badFile)
		require.Error(t, err)
		_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "show", badUID)
		require.Error(t, err)
	}
}

func TestCronJobDeliveryDaemonVersion(t *testing.T) {
	for _, action := range []string{"show", "list"} {
		for _, version := range []string{"0.118.0", cli.APIVersionCronDelivery} {
			t.Run(action+"/"+version, func(t *testing.T) {
				var reads atomic.Int32
				var include atomic.Value
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/api/v1/projects":
						_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
					case r.URL.Path == "/api/v1/projects/7":
						_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
					case r.URL.Path == "/api/v1/health":
						_, _ = io.WriteString(w, `{"api_schema_version":"`+version+`"}`)
					case strings.Contains(r.URL.Path, "/cron/jobs"):
						reads.Add(1)
						include.Store(r.URL.Query().Get("include"))
						_, _ = io.WriteString(w, `{"job":{"delivery":{"state":"behind"}},"jobs":[{"delivery":{"state":"behind"}}]}`)
					default:
						t.Errorf("unexpected request: %s", r.URL.Path)
					}
				}))
				t.Cleanup(server.Close)
				args := []string{"job", action}
				if action == "show" {
					args = append(args, cronCLIUID(t))
				}
				_, _, err := executeCronCLI(t, server.URL, nil, args...)
				require.NoError(t, err)
				require.EqualValues(t, 1, reads.Load())
				if version == "0.118.0" {
					require.Equal(t, "", include.Load(), "older daemons fall back to a plain read")
				} else {
					require.Equal(t, "delivery", include.Load())
				}
			})
		}
	}
}
