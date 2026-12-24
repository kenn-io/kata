package croncmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type bundleImportResult struct {
	Items []struct {
		Kind      string `json:"kind"`
		UID       string `json:"uid"`
		SourceUID string `json:"source_uid"`
		Outcome   string `json:"outcome"`
	} `json:"items"`
	DryRun bool `json:"dry_run"`
}

func cronImportFixture(t *testing.T) (*testenv.Env, cron.Bundle) {
	t.Helper()
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	workflowUID := cronCLIUID(t)
	workflow := api.PutCronWorkflowBody{Name: "Inspect", Definition: api.CronWorkflowDefinition{Version: 1, Steps: []api.CronWorkflowStep{{Key: "inspect", Kind: "command", Command: "git status", Options: api.JSONRawObject(`{"large":9007199254740993}`)}}}}
	_, _, err = executeCronCLI(t, env.URL, nil, "workflow", "create", "--uid", workflowUID, "--file", cronCLIFile(t, workflow))
	require.NoError(t, err)
	job := cronCLIJob(t)
	job.Definition.Action = cron.Action{Kind: "execute", WorkflowUID: workflowUID}
	job.Definition.Enabled = true
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", cronCLIUID(t), "--file", cronCLIFile(t, job))
	require.NoError(t, err)
	out, _, err := executeCronCLI(t, env.URL, nil, "export", "--all")
	require.NoError(t, err)
	b, err := cron.ParseBundle([]byte(out))
	require.NoError(t, err)
	return env, b
}

func importBundleCLI(t *testing.T, env *testenv.Env, b cron.Bundle, extra ...string) (bundleImportResult, string, error) {
	t.Helper()
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	args := append([]string{"import", "--file", "-", "--project", "target-project"}, extra...)
	out, _, err := executeCronCLI(t, env.URL, strings.NewReader(string(raw)), args...)
	var result bundleImportResult
	if out != "" {
		require.NoError(t, json.Unmarshal([]byte(out), &result), out)
	}
	return result, out, err
}

func TestCronBundleImportRoundtripRetryDryRunAndCopy(t *testing.T) {
	env, b := cronImportFixture(t)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	predicted, _, err := importBundleCLI(t, env, b, "--dry-run")
	require.NoError(t, err)
	require.True(t, predicted.DryRun)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)

	result, out, err := importBundleCLI(t, env, b)
	require.NoError(t, err)
	require.Len(t, result.Items, 2)
	require.Equal(t, "workflow", result.Items[0].Kind)
	require.Equal(t, "created", result.Items[0].Outcome)
	require.Equal(t, "created", result.Items[1].Outcome)
	require.NotContains(t, out, `"definition":`)

	shown, _, err := executeCronCLI(t, env.URL, nil, "job", "show", result.Items[1].UID, "--project", "target-project")
	require.NoError(t, err)
	var job struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(shown), &job))
	require.False(t, job.Job.Definition.Enabled)
	require.Equal(t, result.Items[0].UID, job.Job.Definition.Action.WorkflowUID)
	require.Contains(t, shown, "9007199254740993")

	before, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	retry, _, err := importBundleCLI(t, env, b)
	require.NoError(t, err)
	for _, item := range retry.Items {
		require.Equal(t, "unchanged", item.Outcome)
	}
	after, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)

	copied, _, err := executeCronCLI(t, env.URL, nil, "copy", "--job", b.Jobs[0].UID, "--to-project", "target-project")
	require.NoError(t, err)
	require.Contains(t, copied, `"unchanged"`)
}

func TestCronBundleImportConflictReplaceEnablementAndTombstone(t *testing.T) {
	env, b := cronImportFixture(t)
	first, _, err := importBundleCLI(t, env, b)
	require.NoError(t, err)

	// Enabling a copy at the destination is preserved across retry and plain --replace,
	// while other edits conflict until --replace.
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	job, err := env.DB.CronJob(t.Context(), target.ID, first.Items[1].UID)
	require.NoError(t, err)
	job.Definition.Enabled = true
	_, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: target.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "operator", Definition: job.Definition})
	require.NoError(t, err)
	res, _, err := importBundleCLI(t, env, b)
	require.NoError(t, err)
	require.Equal(t, "unchanged", res.Items[1].Outcome)

	b.Workflows[0].Name = "Changed workflow"
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	res, _, err = importBundleCLI(t, env, b)
	require.Error(t, err)
	require.Len(t, res.Items, 1)
	require.Equal(t, "conflict", res.Items[0].Outcome)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)

	res, _, err = importBundleCLI(t, env, b, "--replace")
	require.NoError(t, err)
	require.Equal(t, "replaced", res.Items[0].Outcome)
	require.Equal(t, "unchanged", res.Items[1].Outcome)

	// Deleted targets refuse replacement instead of restoring implicitly.
	job, err = env.DB.CronJob(t.Context(), target.ID, first.Items[1].UID)
	require.NoError(t, err)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "delete", job.UID, "--expected-event-uid", job.DefinitionEventUID, "--project", "target-project")
	require.NoError(t, err)
	res, _, err = importBundleCLI(t, env, b, "--replace")
	require.Error(t, err)
	require.Equal(t, "tombstoned", res.Items[len(res.Items)-1].Outcome)
}

func TestCronBundleImportRejectsInvalidPlansBeforeWrites(t *testing.T) {
	env, b := cronImportFixture(t)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)

	// Unmapped issue, wrong project ref, malformed source UID, conflicting mappings.
	unmapped := b
	unmapped.Jobs = append([]cron.BundleDefinition(nil), b.Jobs...)
	var doc map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(unmapped.Jobs[0].Definition, &doc))
	sourceIssue := cronCLIUID(t)
	doc["issue"] = jsontext.Value(`{"kind":"existing","uid":"` + sourceIssue + `"}`)
	unmapped.Jobs[0].Definition, err = json.Marshal(doc)
	require.NoError(t, err)

	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	_, _, err = importBundleCLI(t, env, unmapped)
	require.ErrorContains(t, err, "missing issue mappings")
	_, _, err = importBundleCLI(t, env, unmapped, "--map-issue", cronCLIUID(t)+"=spoke-project#abc4")
	require.ErrorContains(t, err, "issue mapping must resolve in target project target-project")
	_, _, err = importBundleCLI(t, env, unmapped, "--map-issue", "bad=abc4")
	require.ErrorContains(t, err, "cron identity must be a 26-character ULID")
	_, _, err = importBundleCLI(t, env, unmapped, "--map-issue", sourceIssue+"=abc4", "--map-issue", sourceIssue+"=def5")
	require.ErrorContains(t, err, "conflicting issue mappings")

	// Undeclared fixed input value rejects before saving workflows.
	badInputs := b
	badInputs.Jobs = append([]cron.BundleDefinition(nil), b.Jobs...)
	jobDef, err := cron.ParseJob(badInputs.Jobs[0].Definition)
	require.NoError(t, err)
	jobDef.Options = jsontext.Value(`{"input_values":{"removed":1}}`)
	badInputs.Jobs[0].Definition, err = json.Marshal(jobDef)
	require.NoError(t, err)
	report, _, err := importBundleCLI(t, env, badInputs)
	require.ErrorContains(t, err, "removed: undeclared input")
	require.Empty(t, report.Items)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "planning failures must not write any workflow")

	// Date-source mismatch after mapping rejects before saving workflows.
	dateSource, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Date source", Author: "operator"})
	require.NoError(t, err)
	other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Other issue", Author: "operator"})
	require.NoError(t, err)
	before, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	badDates := b
	badDates.Jobs = append([]cron.BundleDefinition(nil), b.Jobs...)
	dateJob, err := cron.ParseJob(badDates.Jobs[0].Definition)
	require.NoError(t, err)
	srcDate, srcTarget := cronCLIUID(t), cronCLIUID(t)
	dateJob.Trigger = cron.Trigger{Kind: "issue-scheduled", IssueUID: srcDate}
	dateJob.Issue = &cron.IssuePolicy{Kind: "existing", UID: srcTarget}
	badDates.Jobs[0].Definition, err = json.Marshal(dateJob)
	require.NoError(t, err)
	_, _, err = importBundleCLI(t, env, badDates, "--map-issue", srcDate+"="+dateSource.ShortID, "--map-issue", srcTarget+"="+other.ShortID)
	require.ErrorContains(t, err, "issue target differs from date source")

	after, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "planning failures must not write any workflow")
	workflows, err := env.DB.ListCronWorkflows(t.Context(), db.CronList{ProjectID: target.ID, IncludeDeleted: true})
	require.NoError(t, err)
	require.Empty(t, workflows)
}

func TestCronBundleImportMappingsAndNativeProgress(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	source, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	target, err := env.DB.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Source parent", Author: "operator"})
	require.NoError(t, err)
	destination, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Destination parent", Author: "operator"})
	require.NoError(t, err)
	other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Other parent", Author: "operator"})
	require.NoError(t, err)

	nativeUID := cronCLIUID(t)
	native := cronCLIRecurringJob(t)
	native.Definition.Issue.ParentUID = parent.UID
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", nativeUID, "--file", cronCLIFile(t, native))
	require.NoError(t, err)
	adapter := cronCLIJob(t)
	adapter.Definition.Trigger = cron.Trigger{Kind: "issue-scheduled", IssueUID: parent.UID}
	adapter.Definition.Issue = &cron.IssuePolicy{Kind: "existing", UID: parent.UID}
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", cronCLIUID(t), "--file", cronCLIFile(t, adapter))
	require.NoError(t, err)

	exported, _, err := executeCronCLI(t, env.URL, nil, "export", "--all")
	require.NoError(t, err)
	b, err := cron.ParseBundle([]byte(exported))
	require.NoError(t, err)

	result, _, err := importBundleCLI(t, env, b, "--map-issue", parent.UID+"="+destination.ShortID)
	require.NoError(t, err)
	require.Len(t, result.Items, 2)
	var nativeCopy string
	for _, item := range result.Items {
		stored, err := env.DB.CronJob(t.Context(), target.ID, item.UID)
		require.NoError(t, err)
		if stored.Definition.Action.Kind == "notify" {
			nativeCopy = item.UID
			require.Equal(t, destination.UID, stored.Definition.Issue.ParentUID)
		} else {
			require.Equal(t, destination.UID, stored.Definition.Trigger.IssueUID)
			require.Equal(t, destination.UID, stored.Definition.Issue.UID)
		}
	}
	require.NotEmpty(t, nativeCopy)
	destination, err = env.DB.IssueByID(t.Context(), destination.ID)
	require.NoError(t, err)
	var metadata map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(destination.Metadata), &metadata))
	require.Contains(t, metadata, "cron.progress."+nativeCopy)
	require.NotContains(t, metadata, "cron.progress."+nativeUID)

	// Re-importing with qualified or ULID target ref is unchanged, while changing parent fails.
	for _, ref := range []string{destination.UID, "target-project#" + destination.ShortID} {
		result, _, err = importBundleCLI(t, env, b, "--map-issue", parent.UID+"="+ref)
		require.NoError(t, err)
		for _, item := range result.Items {
			require.Equal(t, "unchanged", item.Outcome)
		}
	}
	_, _, err = importBundleCLI(t, env, b, "--replace", "--map-issue", parent.UID+"="+other.UID)
	require.ErrorContains(t, err, "immutable")
}

func TestCronBundleImportResumesAfterPartialCommitAndAuthoritativeConflicts(t *testing.T) {
	t.Run("partial commit response loss", func(t *testing.T) {
		env, b := cronImportFixture(t)
		source, err := env.DB.ProjectByName(t.Context(), "spoke-project")
		require.NoError(t, err)
		secondWF, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: source.ID, Name: "Second", Actor: "operator", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "second", Kind: "command", Command: "true"}}}})
		require.NoError(t, err)
		sourceJob, err := env.DB.CronJob(t.Context(), source.ID, b.Jobs[0].UID)
		require.NoError(t, err)
		sourceJob.Definition.Action.WorkflowUID = secondWF.UID
		_, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: source.ID, UID: sourceJob.UID, ExpectedEventUID: sourceJob.DefinitionEventUID, Name: sourceJob.Name, Actor: "operator", Definition: sourceJob.Definition})
		require.NoError(t, err)
		exported, _, err := executeCronCLI(t, env.URL, nil, "export", "--all")
		require.NoError(t, err)
		b, err = cron.ParseBundle([]byte(exported))
		require.NoError(t, err)
		target, err := env.DB.ProjectByName(t.Context(), "target-project")
		require.NoError(t, err)
		plan, err := cron.PlanBundle(b, cron.BundleTarget{ProjectUID: target.UID})
		require.NoError(t, err)
		require.Len(t, plan.Workflows, 2)

		var fault atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, env.URL+r.URL.RequestURI(), r.Body) //nolint:gosec // Owned fixture daemon.
			require.NoError(t, err)
			req.Header = r.Header.Clone()
			resp, err := env.HTTP.Do(req) //nolint:gosec // Owned fixture daemon.
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			status := resp.StatusCode
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/cron/workflows/"+plan.Workflows[1].UID) && status == 200 && fault.CompareAndSwap(false, true) {
				status = http.StatusServiceUnavailable
				body = []byte(`{"error":{"code":"unavailable","message":"reply lost after commit"}}`)
			}
			maps.Copy(w.Header(), resp.Header)
			w.Header().Del("Content-Length")
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}))
		t.Cleanup(server.Close)

		raw, err := json.Marshal(b)
		require.NoError(t, err)
		args := []string{"import", "--project", "target-project", "--file", "-"}
		out, _, err := executeCronCLI(t, server.URL, strings.NewReader(string(raw)), args...)
		require.Error(t, err)
		var report bundleImportResult
		require.NoError(t, json.Unmarshal([]byte(out), &report))
		require.Len(t, report.Items, 2)
		require.Equal(t, "uncertain", report.Items[1].Outcome)

		before, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		out, _, err = executeCronCLI(t, server.URL, strings.NewReader(string(raw)), args...)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal([]byte(out), &report))
		require.Equal(t, []string{"unchanged", "unchanged", "created"}, []string{report.Items[0].Outcome, report.Items[1].Outcome, report.Items[2].Outcome})
		after, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, before+1, after, "only the pending job emits a new event")
	})

	for _, scenario := range []string{"wrong UID", "other conflict", "CAS race", "lost accepted response"} {
		t.Run(scenario, func(t *testing.T) {
			source, target, jobUID, eventUID := cronCLIUID(t), cronCLIUID(t), cronCLIUID(t), cronCLIUID(t)
			input := cronCLIJob(t)
			raw, err := json.Marshal(input.Definition.Native())
			require.NoError(t, err)
			b := cron.Bundle{Format: "kata.cron.bundle", Version: 1, Source: cron.BundleSource{ProjectUID: source, ProjectName: "source-project", ExportedAt: "2026-11-04T00:00:00Z"}, Jobs: []cron.BundleDefinition{{UID: jobUID, Name: input.Name, Definition: raw}}, Workflows: []cron.BundleDefinition{}}
			plan, err := cron.PlanBundle(b, cron.BundleTarget{ProjectUID: target})
			require.NoError(t, err)
			current := map[string]any{"uid": plan.Jobs[0].UID, "project_id": 7, "name": plan.Jobs[0].Name, "definition_event_uid": eventUID, "definition": plan.Jobs[0].Definition}
			code := "cron_conflict"
			switch scenario {
			case "CAS race":
				current["name"] = "Other definition"
			case "wrong UID":
				current["uid"] = cronCLIUID(t)
			case "other conflict":
				code = "federated_read_only"
			}
			puts, reads := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/projects" {
					_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project","uid":"`+target+`"}]}`)
					return
				}
				if r.URL.Path == "/api/v1/projects/7" {
					_, _ = io.WriteString(w, `{"aliases":[]}`)
					return
				}
				if r.Method == http.MethodGet {
					reads++
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"stale local projection"}}`)
					return
				}
				puts++
				if scenario == "lost accepted response" && puts == 1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					require.NoError(t, err)
					_ = conn.Close()
					return
				}
				w.WriteHeader(http.StatusConflict)
				require.NoError(t, json.MarshalWrite(w, map[string]any{"error": map[string]any{"code": code, "message": "conflict", "data": map[string]any{"current": current}}}))
			}))
			t.Cleanup(server.Close)
			encoded, err := json.Marshal(b)
			require.NoError(t, err)
			args := []string{"import", "--file", "-"}
			if scenario == "CAS race" {
				args = append(args, "--replace")
			}
			out, _, err := executeCronCLI(t, server.URL, strings.NewReader(string(encoded)), args...)
			var report bundleImportResult
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			switch scenario {
			case "lost accepted response":
				require.Error(t, err)
				require.Equal(t, "uncertain", report.Items[0].Outcome)
				out, _, err = executeCronCLI(t, server.URL, strings.NewReader(string(encoded)), args...)
				require.NoError(t, err)
				require.Contains(t, out, `"unchanged"`)
			case "other conflict":
				require.Error(t, err)
				require.Equal(t, "failed", report.Items[0].Outcome)
			default:
				require.Error(t, err)
				require.Equal(t, "conflict", report.Items[0].Outcome)
			}
			require.Zero(t, reads, "conflict recovery must not consult the stale spoke projection")
		})
	}
}

func TestCronBundleImportCopyUnboundRemoteDoesNotSendPath(t *testing.T) {
	for _, operation := range []string{"import", "copy"} {
		t.Run(operation, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
			server, recorder := realdaemon.ProjectResolutionProxy(t, env, "")
			workspace := t.TempDir()
			t.Chdir(workspace)
			selection := realdaemon.SelectProjectResolutionRemote(t, env, workspace, server.URL, "environment")
			id := cronCLIUID(t)
			b := cron.Bundle{Format: "kata.cron.bundle", Version: 1, Source: cron.BundleSource{ProjectUID: id, ProjectName: "spoke-project", ExportedAt: "2026-11-04T00:00:00Z"}, Jobs: []cron.BundleDefinition{}, Workflows: []cron.BundleDefinition{}}
			raw, err := json.Marshal(b)
			require.NoError(t, err)
			clitest.ResetFlags(t)
			cmd := clitest.NewRootCmd()
			var out, diagnostics bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&diagnostics)
			cmd.SetIn(bytes.NewReader(raw))
			cmd.SetContext(t.Context())
			args := []string{"cron", "import", "--file", "-", "--json"}
			if operation == "copy" {
				args = []string{"cron", "copy", "--job", id, "--to-project", "target-project", "--json"}
			}
			cmd.SetArgs(append(args, selection...))
			err = cmd.Execute()
			require.Empty(t, recorder.Take(), "remote resolution must not receive client paths")
			clitest.AssertCLIErrorMatches(t, err, clitest.UnboundRemoteProjectError())
		})
	}
}

func TestCronBundleNamedDaemonPipeline(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	source := testenv.New(t, testenv.WithAuthToken("source-token"))
	project, err := source.DB.CreateProject(t.Context(), "source-project")
	require.NoError(t, err)
	workflow, _, err := source.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(t, err)
	jobDefinition := cronCLIJob(t).Definition.Native()
	jobDefinition.Action = cron.Action{Kind: "execute", WorkflowUID: workflow.UID}
	_, _, err = source.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "operator", Definition: jobDefinition})
	require.NoError(t, err)

	target := testenv.New(t, testenv.WithAuthToken("target-token"))
	destination, err := target.DB.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)

	clientHome := t.TempDir()
	t.Setenv("KATA_HOME", clientHome)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("BUNDLE_SOURCE_TOKEN", "source-token")
	t.Setenv("BUNDLE_TARGET_TOKEN", "target-token")
	catalog := fmt.Sprintf("[[daemon]]\nname = \"source-hub\"\nurl = %q\ntoken_env = \"BUNDLE_SOURCE_TOKEN\"\n\n[[daemon]]\nname = \"target-hub\"\nurl = %q\ntoken_env = \"BUNDLE_TARGET_TOKEN\"\n", source.URL, target.URL)
	require.NoError(t, os.WriteFile(filepath.Join(clientHome, "config.toml"), []byte(catalog), 0o600))

	exported, err := realdaemon.RunCmdOutput(t, nil, "--daemon", "source-hub", "--project", "source-project", "cron", "export", "--all")
	require.NoError(t, err)
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(t.Context())
	cmd.SetIn(strings.NewReader(exported))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--daemon", "target-hub", "--project", "target-project", "cron", "import", "--file", "-"})
	require.NoError(t, cmd.Execute(), out.String())
	require.Contains(t, out.String(), `"created"`)
	jobs, err := target.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: destination.ID})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
}

func TestCronBundleCLIFailsOnUnfollowedNon2xxResponses(t *testing.T) {
	_, b := cronImportFixture(t)
	rawBundle, err := json.Marshal(b)
	require.NoError(t, err)

	var puts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"target-project","uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/resolve":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"target-project"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/7":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"target-project","uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"},"aliases":[]}`)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/projects/7/cron/"):
			puts.Add(1)
			// Redirect without Location header is not followed by net/http and returns 307 directly.
			w.WriteHeader(http.StatusTemporaryRedirect)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/projects/7/cron/"):
			w.WriteHeader(http.StatusNotModified)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	importOut, _, err := executeCronCLI(t, server.URL, bytes.NewReader(rawBundle), "import", "--file", "-", "--project", "target-project")
	require.ErrorContains(t, err, "HTTP 307")
	require.Equal(t, int32(1), puts.Load(), "import must stop after the failed write")
	var result bundleImportResult
	require.NoError(t, json.Unmarshal([]byte(importOut), &result), importOut)
	require.Len(t, result.Items, 1)
	require.Equal(t, "failed", result.Items[0].Outcome)

	exportOut, _, err := executeCronCLI(t, server.URL, nil, "export", "--job", b.Jobs[0].UID, "--project", "target-project")
	require.ErrorContains(t, err, "HTTP 304")
	require.Empty(t, exportOut, "failed export must not emit an incomplete bundle")
}
