package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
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
	t.Setenv("KATA_AUTHOR", "operator")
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
	dry, _, err := importBundleCLI(t, env, b, "--dry-run")
	require.NoError(t, err)
	for _, item := range dry.Items {
		require.Equal(t, "unchanged", item.Outcome)
	}
	after, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	copied, _, err := executeCronCLI(t, env.URL, nil, "copy", "--job", b.Jobs[0].UID, "--to-project", "target-project")
	require.NoError(t, err)
	require.Contains(t, copied, `"unchanged"`)
}

func TestCronBundleImportConflictReplaceAndWorkflowStop(t *testing.T) {
	env, b := cronImportFixture(t)
	first, _, err := importBundleCLI(t, env, b)
	require.NoError(t, err)
	b.Workflows[0].Name = "Changed workflow"
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	result, _, err := importBundleCLI(t, env, b)
	require.Error(t, err)
	require.Len(t, result.Items, 1)
	require.Equal(t, "conflict", result.Items[0].Outcome)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	result, _, err = importBundleCLI(t, env, b, "--replace", "--dry-run")
	require.NoError(t, err)
	require.Equal(t, "replaced", result.Items[0].Outcome)
	after, err = env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	result, _, err = importBundleCLI(t, env, b, "--replace")
	require.NoError(t, err)
	require.Equal(t, "replaced", result.Items[0].Outcome)
	require.Equal(t, "unchanged", result.Items[1].Outcome)
	shown, _, err := executeCronCLI(t, env.URL, nil, "job", "show", first.Items[1].UID, "--project", "target-project")
	require.NoError(t, err)
	var job struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(shown), &job))
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "delete", first.Items[1].UID, "--expected-event-uid", job.Job.DefinitionEventUID, "--project", "target-project")
	require.NoError(t, err)
	result, _, err = importBundleCLI(t, env, b, "--replace")
	require.Error(t, err)
	require.Equal(t, "tombstoned", result.Items[len(result.Items)-1].Outcome)
}

func TestCronBundleImportRejectsUnmappedIssuesBeforeWrites(t *testing.T) {
	env, b := cronImportFixture(t)
	var doc map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(b.Jobs[0].Definition, &doc))
	sourceIssue := cronCLIUID(t)
	doc["issue"] = jsontext.Value(`{"kind":"existing","uid":"` + sourceIssue + `"}`)
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	b.Jobs[0].Definition = raw
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	_, _, err = importBundleCLI(t, env, b)
	require.ErrorContains(t, err, "missing issue mappings")
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, _, err = importBundleCLI(t, env, b, "--map-issue", cronCLIUID(t)+"=spoke-project#abc4")
	require.ErrorContains(t, err, "issue mapping must resolve in target project target-project")
	_, _, err = importBundleCLI(t, env, b, "--map-issue", "bad=abc4")
	require.ErrorContains(t, err, "cron identity must be a 26-character ULID")
	_, _, err = importBundleCLI(t, env, b, "--map-issue", sourceIssue+"=abc4", "--map-issue", sourceIssue+"=def5")
	require.ErrorContains(t, err, "conflicting issue mappings")
}

func TestCronBundleImportPreservesOperatorEditUntilReplace(t *testing.T) {
	env, b := cronImportFixture(t)
	first, _, err := importBundleCLI(t, env, b)
	require.NoError(t, err)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	job, err := env.DB.CronJob(t.Context(), target.ID, first.Items[1].UID)
	require.NoError(t, err)
	job.Definition.Enabled = true
	job.Name = "Operator edit"
	_, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: target.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "operator", Definition: job.Definition})
	require.NoError(t, err)
	result, _, err := importBundleCLI(t, env, b)
	require.ErrorContains(t, err, "differs")
	require.Equal(t, "conflict", result.Items[1].Outcome)
	result, _, err = importBundleCLI(t, env, b, "--replace")
	require.NoError(t, err)
	require.Equal(t, "replaced", result.Items[1].Outcome)
	job, err = env.DB.CronJob(t.Context(), target.ID, job.UID)
	require.NoError(t, err)
	require.True(t, job.Definition.Enabled)
	require.NotEqual(t, "Operator edit", job.Name)
}

func TestCronBundleImportExistingEnablement(t *testing.T) {
	for _, sourceEnabled := range []bool{false, true} {
		for _, destEnabled := range []bool{false, true} {
			for _, flags := range [][]string{nil, {"--keep-enabled"}, {"--replace"}, {"--replace", "--keep-enabled"}} {
				t.Run(fmt.Sprintf("source=%t/dest=%t/flags=%v", sourceEnabled, destEnabled, flags), func(t *testing.T) {
					env, b := cronImportFixture(t)
					var def cron.JobDefinition
					require.NoError(t, json.Unmarshal(b.Jobs[0].Definition, &def))
					def.Enabled = sourceEnabled
					b.Jobs[0].Definition, _ = json.Marshal(def)
					first, _, err := importBundleCLI(t, env, b)
					require.NoError(t, err)
					target, err := env.DB.ProjectByName(t.Context(), "target-project")
					require.NoError(t, err)
					job, err := env.DB.CronJob(t.Context(), target.ID, first.Items[1].UID)
					require.NoError(t, err)
					if destEnabled {
						job.Definition.Enabled = true
						_, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: target.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Actor: "operator", Definition: job.Definition})
						require.NoError(t, err)
					}
					before, err := env.DB.MaxEventID(t.Context())
					require.NoError(t, err)
					dryFlags := append(append([]string{}, flags...), "--dry-run")
					dry, _, err := importBundleCLI(t, env, b, dryFlags...)
					require.NoError(t, err)
					after, err := env.DB.MaxEventID(t.Context())
					require.NoError(t, err)
					require.Equal(t, before, after)
					result, _, err := importBundleCLI(t, env, b, flags...)
					require.NoError(t, err)
					want := destEnabled
					if len(flags) == 2 {
						want = sourceEnabled
					}
					outcome := "unchanged"
					if want != destEnabled {
						outcome = "replaced"
					}
					require.Equal(t, outcome, dry.Items[1].Outcome)
					require.Equal(t, outcome, result.Items[1].Outcome)
					job, err = env.DB.CronJob(t.Context(), target.ID, job.UID)
					require.NoError(t, err)
					require.Equal(t, want, job.Definition.Enabled)
				})
			}
		}
	}
}

func TestCronBundleReplaceExpandedHistoricalJob(t *testing.T) {
	env, bundle := cronImportFixture(t)
	initial, _, err := importBundleCLI(t, env, bundle)
	require.NoError(t, err)
	require.Len(t, initial.Items, 2)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	id := initial.Items[1].UID
	job, err := env.DB.CronJob(t.Context(), target.ID, id)
	require.NoError(t, err)

	raw, err := json.Marshal(job.Definition)
	require.NoError(t, err)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &fields))
	// The API adds enabled:false when reading a historical job without this field.
	delete(fields, "enabled")
	fields["options"] = jsontext.Value(`{"padding":""}`)
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	fields["options"] = jsontext.Value(`{"padding":"` + strings.Repeat("x", cron.DefinitionLimit-len(raw)) + `"}`)
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	require.Len(t, raw, cron.DefinitionLimit)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, string(raw), id)
	require.NoError(t, err)

	t.Run("dry-run", func(t *testing.T) {
		report, _, err := importBundleCLI(t, env, bundle, "--replace", "--dry-run")
		require.NoError(t, err)
		require.Len(t, report.Items, 2)
		require.Equal(t, "replaced", report.Items[1].Outcome)
		after, err := env.DB.CronJob(t.Context(), target.ID, id)
		require.NoError(t, err)
		require.Equal(t, job.DefinitionEventUID, after.DefinitionEventUID)
	})
	t.Run("execute", func(t *testing.T) {
		report, _, err := importBundleCLI(t, env, bundle, "--replace")
		require.NoError(t, err)
		require.Len(t, report.Items, 2)
		require.Equal(t, "replaced", report.Items[1].Outcome)
		after, err := env.DB.CronJob(t.Context(), target.ID, id)
		require.NoError(t, err)
		require.NotEqual(t, job.DefinitionEventUID, after.DefinitionEventUID)
		require.Equal(t, job.Definition.Options, after.Definition.Options)
	})
}

func TestCronBundleImportRejectsInvalidInputsBeforeWrites(t *testing.T) {
	env, bundle := cronImportFixture(t)
	job, err := cron.ParseJob(bundle.Jobs[0].Definition)
	require.NoError(t, err)
	// The bundled workflow declares no inputs, so this fixed value is undeclared.
	job.Options = jsontext.Value(`{"input_values":{"removed":1}}`)
	bundle.Jobs[0].Definition, err = json.Marshal(job)
	require.NoError(t, err)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		report, _, err := importBundleCLI(t, env, bundle, extra...)
		require.ErrorContains(t, err, "removed: undeclared input", "extra %v", extra)
		require.Empty(t, report.Items)
		workflows, err := env.DB.ListCronWorkflows(t.Context(), db.CronList{ProjectID: target.ID, IncludeDeleted: true})
		require.NoError(t, err)
		require.Empty(t, workflows, "no workflow is saved when a job would be rejected")
	}
}

// The daemon refuses an execute job whose issue differs from its date-source
// issue. Planning must compare the remapped issues so neither a dry run nor a
// real import gets past planning, and no workflow is saved first.
func TestCronBundleImportRejectsDateSourceMismatchBeforeWrites(t *testing.T) {
	env, bundle := cronImportFixture(t)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	dateSource, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Date source", Author: "operator"})
	require.NoError(t, err)
	other, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Other issue", Author: "operator"})
	require.NoError(t, err)
	job, err := cron.ParseJob(bundle.Jobs[0].Definition)
	require.NoError(t, err)
	sourceDate, sourceTarget := cronCLIUID(t), cronCLIUID(t)
	job.Trigger = cron.Trigger{Kind: "issue-scheduled", IssueUID: sourceDate}
	job.Issue = &cron.IssuePolicy{Kind: "existing", UID: sourceTarget}
	bundle.Jobs[0].Definition, err = json.Marshal(job)
	require.NoError(t, err)
	mappings := []string{"--map-issue", sourceDate + "=" + dateSource.ShortID, "--map-issue", sourceTarget + "=" + other.ShortID}
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		report, _, err := importBundleCLI(t, env, bundle, append(mappings, extra...)...)
		require.ErrorContains(t, err, "issue target differs from date source", "extra %v", extra)
		require.Empty(t, report.Items)
		workflows, err := env.DB.ListCronWorkflows(t.Context(), db.CronList{ProjectID: target.ID, IncludeDeleted: true})
		require.NoError(t, err)
		require.Empty(t, workflows, "no workflow is saved when the job would be rejected")
	}
}

func TestCronBundleReplaceExpandedHistoricalWorkflow(t *testing.T) {
	env, bundle := cronImportFixture(t)
	initial, _, err := importBundleCLI(t, env, bundle)
	require.NoError(t, err)
	require.Len(t, initial.Items, 2)
	target, err := env.DB.ProjectByName(t.Context(), "target-project")
	require.NoError(t, err)
	id := initial.Items[0].UID
	workflow, err := env.DB.CronWorkflow(t.Context(), target.ID, id)
	require.NoError(t, err)

	raw, err := json.Marshal(workflow.Definition)
	require.NoError(t, err)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &fields))
	var steps []map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(fields["steps"], &steps))
	// The API adds key:"" when reading a historical step without this field.
	delete(steps[0], "key")
	fields["steps"], err = json.Marshal(steps)
	require.NoError(t, err)
	fields["options"] = jsontext.Value(`{"padding":""}`)
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	fields["options"] = jsontext.Value(`{"padding":"` + strings.Repeat("x", cron.DefinitionLimit-len(raw)) + `"}`)
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	require.Len(t, raw, cron.DefinitionLimit)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, string(raw), id)
	require.NoError(t, err)
	shown, _, err := executeCronCLI(t, env.URL, nil, "workflow", "show", id, "--project", "target-project")
	require.NoError(t, err)
	var response struct {
		Workflow struct {
			Definition jsontext.Value `json:"definition"`
		} `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(shown), &response))
	require.Greater(t, len(response.Workflow.Definition), cron.DefinitionLimit, "the API document expands past the stored limit")

	t.Run("dry-run", func(t *testing.T) {
		report, _, err := importBundleCLI(t, env, bundle, "--replace", "--dry-run")
		require.NoError(t, err)
		require.Len(t, report.Items, 2)
		require.Equal(t, "replaced", report.Items[0].Outcome)
		after, err := env.DB.CronWorkflow(t.Context(), target.ID, id)
		require.NoError(t, err)
		require.Equal(t, workflow.DefinitionEventUID, after.DefinitionEventUID)
	})
	t.Run("execute", func(t *testing.T) {
		report, _, err := importBundleCLI(t, env, bundle, "--replace")
		require.NoError(t, err)
		require.Len(t, report.Items, 2)
		require.Equal(t, "replaced", report.Items[0].Outcome)
		after, err := env.DB.CronWorkflow(t.Context(), target.ID, id)
		require.NoError(t, err)
		require.NotEqual(t, workflow.DefinitionEventUID, after.DefinitionEventUID)
		require.Equal(t, "inspect", after.Definition.Steps[0].Key)
	})
}
