package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
)

func bundlePlanFixture(t *testing.T) Bundle {
	t.Helper()
	b := testBundle()
	job := JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger:     Trigger{Kind: "issue-scheduled", IssueUID: bundleTestUID},
		Action:      Action{Kind: "execute", WorkflowUID: bundleWorkflowUID},
		Issue:       &IssuePolicy{Kind: "existing", UID: bundleTestUID},
		Overlap:     "forbid",
		Catchup:     "latest",
		CheckoutKey: "checkout",
		Options:     jsontext.Value(`{"source":"` + bundleTestUID + `","large":9007199254740993}`),
	}
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	b.Jobs = []BundleDefinition{{UID: bundleTestUID, Name: "Inspect", Definition: raw}}
	return b
}

func TestBundlePlanRemapsReferencesAndPreservesOpaqueContent(t *testing.T) {
	const targetProject = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	const targetIssue = "01ARZ3NDEKTSV4RRFFQ69G5FB9"
	b := bundlePlanFixture(t)
	workflow, err := ParseWorkflow(b.Workflows[0].Definition)
	require.NoError(t, err)
	workflow.Steps[0].Command = "echo " + bundleTestUID
	b.Workflows[0].Definition, err = json.Marshal(workflow)
	require.NoError(t, err)

	before, err := json.Marshal(b)
	require.NoError(t, err)

	target := BundleTarget{ProjectUID: targetProject, IssueMappings: map[string]string{bundleTestUID: targetIssue}}
	plan, err := PlanBundle(b, target)
	require.NoError(t, err)

	after, err := json.Marshal(b)
	require.NoError(t, err)
	require.Equal(t, before, after, "planning must not mutate the input bundle")

	// Independently computed from the ULID timestamp, SHA-256 seed bytes, and Crockford encoding.
	require.Equal(t, "01ARZ3NDEKWS85Y1WRYKMDFE5G", plan.Jobs[0].UID)
	require.Equal(t, uid.MustTime(bundleTestUID), uid.MustTime(plan.Jobs[0].UID))

	// Deterministic across calls and separated per target project.
	again, err := PlanBundle(b, target)
	require.NoError(t, err)
	require.Equal(t, plan, again)
	other, err := PlanBundle(b, BundleTarget{ProjectUID: targetIssue, IssueMappings: map[string]string{bundleTestUID: targetIssue}})
	require.NoError(t, err)
	require.NotEqual(t, plan.Jobs[0].UID, other.Jobs[0].UID)
	require.NotEqual(t, plan.Workflows[0].UID, other.Workflows[0].UID)

	plannedJob, err := ParseJob(plan.Jobs[0].Definition)
	require.NoError(t, err)
	require.Equal(t, plan.Workflows[0].UID, plannedJob.Action.WorkflowUID)
	require.Equal(t, targetIssue, plannedJob.Trigger.IssueUID)
	require.Equal(t, targetIssue, plannedJob.Issue.UID)
	require.Equal(t, `{"source":"`+bundleTestUID+`","large":9007199254740993}`, string(plannedJob.Options))

	plannedWorkflow, err := ParseWorkflow(plan.Workflows[0].Definition)
	require.NoError(t, err)
	require.Equal(t, "echo "+bundleTestUID, plannedWorkflow.Steps[0].Command)
}

func TestBundlePlanSameProjectAndEnabledTruthTable(t *testing.T) {
	b := bundlePlanFixture(t)
	plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	require.NoError(t, err)
	job, err := ParseJob(plan.Jobs[0].Definition)
	require.NoError(t, err)
	require.Equal(t, bundleTestUID, job.Issue.UID)

	// Explicit mappings override retention in the same project.
	plan, err = PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, IssueMappings: map[string]string{bundleTestUID: bundleWorkflowUID}})
	require.NoError(t, err)
	job, err = ParseJob(plan.Jobs[0].Definition)
	require.NoError(t, err)
	require.Equal(t, bundleWorkflowUID, job.Issue.UID)

	for _, enabled := range []bool{false, true} {
		for _, keep := range []bool{false, true} {
			jobDef, err := ParseJob(b.Jobs[0].Definition)
			require.NoError(t, err)
			jobDef.Enabled = enabled
			b.Jobs[0].Definition, err = json.Marshal(jobDef)
			require.NoError(t, err)
			planned, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, KeepEnabled: keep})
			require.NoError(t, err)
			got, err := ParseJob(planned.Jobs[0].Definition)
			require.NoError(t, err)
			require.Equal(t, enabled && keep, got.Enabled)
		}
	}

	b.Workflows[0].Definition = []byte(`{"version":1,"steps":[]}`)
	require.NoError(t, b.Validate())
	_, err = PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	require.ErrorContains(t, err, "workflow requires steps")
}

func TestBundlePlanNormalizesWriteDefaultsAndReviewOrder(t *testing.T) {
	b := bundlePlanFixture(t)
	b.Workflows[0].Definition = []byte(`{"version":1,"options":{},"steps":[{"key":"inspect","kind":"command","command":"git status","after":[],"retries":0,"options":{"large":9007199254740993}}]}`)
	var job JobDefinition
	require.NoError(t, json.Unmarshal(b.Jobs[0].Definition, &job))
	job.SecretRefs = map[string]string{"service": "credential"}
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	b.Jobs[0].Definition = raw
	native := BundleDefinition{
		UID: bundleWorkflowUID, Name: "Native",
		Definition: []byte(`{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"interval","interval_seconds":3600},"action":{"kind":"notify","recipient":"current-owner-or-author"},"issue":{"kind":"per-run","parent_uid":"` + bundleWorkflowUID + `","title":"Inspect"},"overlap":"allow","catchup":"all"}`),
	}
	b.Jobs = append(b.Jobs, native)
	target := BundleTarget{ProjectUID: b.Source.ProjectUID, IssueMappings: map[string]string{bundleTestUID: bundleWorkflowUID, bundleWorkflowUID: bundleTestUID}}
	plan, err := PlanBundle(b, target)
	require.NoError(t, err)
	require.NotContains(t, string(plan.Workflows[0].Definition), `"after":[]`)
	require.NotContains(t, string(plan.Workflows[0].Definition), `"retries":0`)
	require.Equal(t, []BundleReview{
		{Kind: "workflow", SourceUID: bundleWorkflowUID, Fields: []string{"options", "steps[0].options"}},
		{Kind: "job", SourceUID: bundleTestUID, Fields: []string{"checkout_key", "secret_refs", "options"}},
		{Kind: "job", SourceUID: bundleWorkflowUID, Fields: []string{"action.recipient"}},
	}, plan.Review)
	b.Jobs[0], b.Jobs[1] = b.Jobs[1], b.Jobs[0]
	reordered, err := PlanBundle(b, target)
	require.NoError(t, err)
	require.Equal(t, plan, reordered)
}

func TestBundlePlanMappingDiagnosticsAndWriteLimit(t *testing.T) {
	b := bundlePlanFixture(t)
	second := b.Jobs[0]
	second.UID = bundleWorkflowUID
	var job JobDefinition
	require.NoError(t, json.Unmarshal(second.Definition, &job))
	job.Trigger.IssueUID = bundleWorkflowUID
	job.Issue.UID = bundleWorkflowUID
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	second.Definition = raw
	b.Jobs = append(b.Jobs, second)
	_, err = PlanBundle(b, BundleTarget{ProjectUID: bundleWorkflowUID})
	require.ErrorContains(t, err, bundleTestUID)
	require.ErrorContains(t, err, bundleWorkflowUID)

	_, err = PlanBundle(bundlePlanFixture(t), BundleTarget{ProjectUID: b.Source.ProjectUID, IssueMappings: map[string]string{bundleWorkflowUID: bundleTestUID}})
	require.ErrorContains(t, err, "unused issue mappings")

	// Indented input larger than DefinitionLimit still plans when compact encoding fits.
	sized := bundlePlanFixture(t)
	j, err := ParseJob(sized.Jobs[0].Definition)
	require.NoError(t, err)
	j.Options = []byte(`{"padding":""}`)
	raw, err = json.Marshal(j, json.Deterministic(true))
	require.NoError(t, err)
	j.Options = []byte(`{"padding":"` + strings.Repeat("x", DefinitionLimit-len(raw)) + `"}`)
	raw, err = json.Marshal(j, json.Deterministic(true))
	require.NoError(t, err)
	require.Len(t, raw, DefinitionLimit)
	sized.Jobs[0].Definition = raw
	// Disabling replaces "true" with "false" (+1 byte), crossing the limit.
	_, err = PlanBundle(sized, BundleTarget{ProjectUID: sized.Source.ProjectUID})
	require.ErrorContains(t, err, "size")
	require.NoError(t, sized.Jobs[0].Definition.Indent())
	require.Greater(t, len(sized.Jobs[0].Definition), DefinitionLimit)
	plan, err := PlanBundle(sized, BundleTarget{ProjectUID: sized.Source.ProjectUID, KeepEnabled: true})
	require.NoError(t, err)
	require.Len(t, plan.Jobs[0].Definition, DefinitionLimit)
}

func TestBundlePlanValidatesInputsArgvAndDateSource(t *testing.T) {
	const declared = `{"inputs":{"count":{"type":"int","min":1,"max":9}}}`
	planWith := func(t *testing.T, wfOpts, jobOpts string, mutate func(*JobDefinition)) (ImportPlan, error) {
		t.Helper()
		b := bundlePlanFixture(t)
		wf, err := ParseWorkflow(b.Workflows[0].Definition)
		require.NoError(t, err)
		if wfOpts != "" {
			wf.Options = jsontext.Value(wfOpts)
		}
		b.Workflows[0].Definition, err = json.Marshal(wf)
		require.NoError(t, err)
		job, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(t, err)
		if jobOpts != "" {
			job.Options = jsontext.Value(jobOpts)
		}
		if mutate != nil {
			mutate(&job)
		}
		b.Jobs[0].Definition, err = json.Marshal(job)
		require.NoError(t, err)
		return PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	}
	for name, tc := range map[string]struct {
		wfOpts, jobOpts, want string
		mutate                func(*JobDefinition)
	}{
		"bad declaration": {wfOpts: `{"inputs":{"count":{"type":"nope"}}}`, want: "invalid type"},
		"undeclared":      {wfOpts: declared, jobOpts: `{"input_values":{"extra":1}}`, want: "extra: undeclared input"},
		"out of range":    {wfOpts: declared, jobOpts: `{"input_values":{"count":10}}`, want: "invalid input value"},
		"notify job": {
			wfOpts: declared, jobOpts: `{"input_values":{"count":1}}`, want: "notify jobs cannot use inputs",
			mutate: func(j *JobDefinition) {
				j.Action = Action{Kind: "notify", Recipient: "operator", Message: "Review"}
				j.CheckoutKey = ""
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := planWith(t, tc.wfOpts, tc.jobOpts, tc.mutate)
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, tc.want)
		})
	}
	got, err := planWith(t, declared, `{"input_values":{"count":3}}`, nil)
	require.NoError(t, err)
	job, err := ParseJob(got.Jobs[0].Definition)
	require.NoError(t, err)
	require.JSONEq(t, `{"input_values":{"count":3}}`, string(job.Options))

	// Null argv shapes are rejected before typed decoding turns them into zero values.
	for _, def := range []string{
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":null}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf",null]}]}`,
	} {
		b := bundlePlanFixture(t)
		b.Workflows[0].Definition = jsontext.Value(def)
		_, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
		require.ErrorIs(t, err, ErrInvalid)
	}

	// Date-source mismatch is checked after remapping, after missing-mapping diagnostics.
	const dateSource, issueTarget = "01ARZ3NDEKTSV4RRFFQ69G5FB1", "01ARZ3NDEKTSV4RRFFQ69G5FB2"
	const first, second = "01ARZ3NDEKTSV4RRFFQ69G5FB3", "01ARZ3NDEKTSV4RRFFQ69G5FB4"
	const otherProject = "01ARZ3NDEKTSV4RRFFQ69G5FB5"
	makeDateBundle := func(mutate func(*JobDefinition)) Bundle {
		b := bundlePlanFixture(t)
		j, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(t, err)
		j.Trigger.IssueUID, j.Issue.UID = dateSource, issueTarget
		if mutate != nil {
			mutate(&j)
		}
		b.Jobs[0].Definition, err = json.Marshal(j)
		require.NoError(t, err)
		return b
	}
	_, err = PlanBundle(makeDateBundle(nil), BundleTarget{ProjectUID: otherProject})
	require.ErrorContains(t, err, fmt.Sprintf("missing issue mappings: %s, %s", dateSource, issueTarget))
	_, err = PlanBundle(makeDateBundle(nil), BundleTarget{ProjectUID: otherProject, IssueMappings: map[string]string{dateSource: first, issueTarget: second}})
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, "issue target differs from date source")
	_, err = PlanBundle(makeDateBundle(nil), BundleTarget{ProjectUID: otherProject, IssueMappings: map[string]string{dateSource: first, issueTarget: first}})
	require.NoError(t, err)
	_, err = PlanBundle(makeDateBundle(func(j *JobDefinition) {
		j.Action = Action{Kind: "notify", Recipient: "operator", Message: "Review"}
		j.CheckoutKey = ""
	}), BundleTarget{ProjectUID: otherProject, IssueMappings: map[string]string{dateSource: first, issueTarget: second}})
	require.NoError(t, err)
}
