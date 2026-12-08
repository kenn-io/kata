package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
	"hegel.dev/go/hegel"
)

func bundlePlanFixture(t *testing.T) Bundle {
	t.Helper()
	b := testBundle()
	job := JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: Trigger{Kind: "issue-scheduled", IssueUID: bundleTestUID}, Action: Action{Kind: "execute", WorkflowUID: bundleWorkflowUID}, Issue: &IssuePolicy{Kind: "existing", UID: bundleTestUID}, Overlap: "forbid", Catchup: "latest", CheckoutKey: "checkout", Options: jsontext.Value(`{"source":"` + bundleTestUID + `","large":9007199254740993}`)}
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	b.Jobs = []BundleDefinition{{UID: bundleTestUID, Name: "Inspect", Definition: raw}}
	return b
}

func drawBundlePlanCase(t *testing.T, ht *hegel.T) (Bundle, BundleTarget, string) {
	b := bundlePlanFixture(t)
	sourceSeed := hegel.Draw(ht, hegel.Text())
	targetSeed := hegel.Draw(ht, hegel.Text())
	issueSeed := hegel.Draw(ht, hegel.Text())
	millis := hegel.Draw(ht, hegel.Integers[int64](0, (1<<48)-1))
	stamp := time.UnixMilli(millis)
	makeUID := func(seed string) string {
		id, err := uid.FromStableSeed([]byte(seed), stamp)
		require.NoError(ht, err)
		return id
	}
	sourceIssue := makeUID("source issue:" + sourceSeed)
	targetIssue := makeUID("target issue:" + issueSeed)
	b.Source.ProjectUID = makeUID("source project:" + sourceSeed)
	b.Workflows[0].UID = makeUID("workflow:" + sourceSeed)
	b.Jobs[0].UID = makeUID("job:" + sourceSeed)
	if hegel.Draw(ht, hegel.Booleans()) {
		b.Jobs[0].UID = b.Workflows[0].UID
	}
	workflow, err := ParseWorkflow(b.Workflows[0].Definition)
	require.NoError(ht, err)
	workflow.Steps[0].Command = "echo " + sourceIssue
	b.Workflows[0].Definition, err = json.Marshal(workflow)
	require.NoError(ht, err)
	job, err := ParseJob(b.Jobs[0].Definition)
	require.NoError(ht, err)
	number := hegel.Draw(ht, hegel.Integers[uint64](0, ^uint64(0)))
	job.Options = []byte(fmt.Sprintf(`{"source":%q,"large":%d}`, sourceIssue, number))
	job.Trigger.IssueUID = sourceIssue
	job.Issue.UID = sourceIssue
	job.Action.WorkflowUID = b.Workflows[0].UID
	switch hegel.Draw(ht, hegel.Integers(0, 2)) {
	case 1:
		job.Trigger = Trigger{Kind: "interval", IntervalSeconds: 3600}
		job.Action = Action{Kind: "notify", Recipient: "current-owner-or-author", Message: sourceIssue}
		job.Issue = &IssuePolicy{Kind: "per-run", ParentUID: sourceIssue, Title: sourceIssue}
		job.CheckoutKey = ""
		job.Options = nil
		job.Overlap = "allow"
	case 2:
		job.Trigger = Trigger{Kind: "issue-deadline", IssueUID: sourceIssue}
		job.Action = Action{Kind: "notify", Recipient: "operator", Message: sourceIssue}
		job.CheckoutKey = ""
	}
	b.Jobs[0].Definition, err = json.Marshal(job, json.Deterministic(true))
	require.NoError(ht, err)
	return b, BundleTarget{ProjectUID: makeUID("target project:" + targetSeed), IssueMappings: map[string]string{sourceIssue: targetIssue}}, targetIssue
}

func TestBundlePlanRemapsOnlyReferencesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b, target, issue := drawBundlePlanCase(t, ht)
		source, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(ht, err)
		plan, err := PlanBundle(b, target)
		require.NoError(ht, err)
		job, err := ParseJob(plan.Jobs[0].Definition)
		require.NoError(ht, err)
		if source.Action.WorkflowUID != "" {
			require.Equal(ht, plan.Workflows[0].UID, job.Action.WorkflowUID)
		} else {
			require.Empty(ht, job.Action.WorkflowUID)
		}
		if source.Trigger.IssueUID != "" {
			require.Equal(ht, issue, job.Trigger.IssueUID)
		}
		if source.Issue.UID != "" {
			require.Equal(ht, issue, job.Issue.UID)
		}
		if source.Issue.ParentUID != "" {
			require.Equal(ht, issue, job.Issue.ParentUID)
		}
	}, hegel.WithTestCases(100))
}

func TestBundlePlanPreservesOpaqueContentProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b, target, _ := drawBundlePlanCase(t, ht)
		source, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(ht, err)
		plan, err := PlanBundle(b, target)
		require.NoError(ht, err)
		job, err := ParseJob(plan.Jobs[0].Definition)
		require.NoError(ht, err)
		require.Equal(ht, source.Options, job.Options)
		require.Equal(ht, source.Action.Message, job.Action.Message)
		require.Equal(ht, source.Issue.Title, job.Issue.Title)
		workflow, err := ParseWorkflow(plan.Workflows[0].Definition)
		require.NoError(ht, err)
		original, err := ParseWorkflow(b.Workflows[0].Definition)
		require.NoError(ht, err)
		require.Equal(ht, original.Steps, workflow.Steps)
	}, hegel.WithTestCases(100))
}

func TestBundlePlanInputImmutabilityProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b, target, _ := drawBundlePlanCase(t, ht)
		before, err := json.Marshal(b)
		require.NoError(ht, err)
		mappings, err := json.Marshal(target.IssueMappings)
		require.NoError(ht, err)
		plan, err := PlanBundle(b, target)
		require.NoError(ht, err)
		plan.Jobs[0].Definition[0] = '['
		plan.Workflows[0].Definition[0] = '['
		after, err := json.Marshal(b)
		require.NoError(ht, err)
		require.Equal(ht, before, after)
		afterMappings, err := json.Marshal(target.IssueMappings)
		require.NoError(ht, err)
		require.Equal(ht, mappings, afterMappings)
	}, hegel.WithTestCases(100))
}

func TestBundlePlanDeterminismAndDomainProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b := bundlePlanFixture(t)
		seed := hegel.Draw(ht, hegel.Text())
		a, err := uid.FromStableSeed([]byte("a:"+seed), time.Unix(1700000000, 0))
		require.NoError(ht, err)
		z, err := uid.FromStableSeed([]byte("z:"+seed), time.Unix(1700000000, 0))
		require.NoError(ht, err)
		target := BundleTarget{ProjectUID: a, IssueMappings: map[string]string{bundleTestUID: bundleWorkflowUID}}
		first, err := PlanBundle(b, target)
		require.NoError(ht, err)
		again, err := PlanBundle(b, target)
		require.NoError(ht, err)
		require.Equal(ht, first, again)
		target.ProjectUID = z
		other, err := PlanBundle(b, target)
		require.NoError(ht, err)
		require.NotEqual(ht, first.Jobs[0].UID, other.Jobs[0].UID)
		require.NotEqual(ht, first.Workflows[0].UID, other.Workflows[0].UID)
	}, hegel.WithTestCases(100))
}

func TestBundlePlanSameProject(t *testing.T) {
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
	b.Workflows[0].Definition = []byte(`{"version":1,"steps":[]}`)
	require.NoError(t, b.Validate())
	_, err = PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	require.ErrorContains(t, err, "workflow requires steps")
}

func TestBundlePlanNormalizesWriteDefaults(t *testing.T) {
	b := bundlePlanFixture(t)
	b.Workflows[0].Definition = []byte(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status","after":[],"retries":0}]}`)
	plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	require.NoError(t, err)
	require.NotContains(t, string(plan.Workflows[0].Definition), `"after":[]`, "the API omits empty optional fields; normalized plans must compare unchanged on retry")
	require.NotContains(t, string(plan.Workflows[0].Definition), `"retries":0`)
}

func TestBundlePlanStableSeedGolden(t *testing.T) {
	b := bundlePlanFixture(t)
	plan, err := PlanBundle(b, BundleTarget{ProjectUID: bundleWorkflowUID, IssueMappings: map[string]string{bundleTestUID: bundleWorkflowUID}})
	require.NoError(t, err)
	// Independently computed from the ULID timestamp, SHA-256 seed bytes and Crockford encoding.
	require.Equal(t, "01ARZ3NDEKWS85Y1WRYKMDFE5G", plan.Jobs[0].UID)
	require.Equal(t, uid.MustTime(bundleTestUID), uid.MustTime(plan.Jobs[0].UID))
}

func TestBundlePlanEnabledTruthTableProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b := bundlePlanFixture(t)
		enabled, keep := hegel.Draw(ht, hegel.Booleans()), hegel.Draw(ht, hegel.Booleans())
		job, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(ht, err)
		job.Enabled = enabled
		b.Jobs[0].Definition, err = json.Marshal(job)
		require.NoError(ht, err)
		plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, KeepEnabled: keep})
		require.NoError(ht, err)
		actual, err := ParseJob(plan.Jobs[0].Definition)
		require.NoError(ht, err)
		require.Equal(ht, enabled && keep, actual.Enabled)
	}, hegel.WithTestCases(100))
}

func TestBundlePlanCompleteMissingMappingList(t *testing.T) {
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
}

func TestBundlePlanFinalDefinitionLimit(t *testing.T) {
	b := bundlePlanFixture(t)
	job, err := ParseJob(b.Jobs[0].Definition)
	require.NoError(t, err)
	job.Options = []byte(`{"padding":""}`)
	raw, err := json.Marshal(job, json.Deterministic(true))
	require.NoError(t, err)
	job.Options = []byte(`{"padding":"` + strings.Repeat("x", DefinitionLimit-len(raw)) + `"}`)
	raw, err = json.Marshal(job, json.Deterministic(true))
	require.NoError(t, err)
	require.Len(t, raw, 262144)
	b.Jobs[0].Definition = raw
	_, err = PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	require.ErrorContains(t, err, "size")
	plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, KeepEnabled: true})
	require.NoError(t, err)
	require.Len(t, plan.Jobs[0].Definition, 262144)

	t.Run("formatted job at write limit", func(t *testing.T) {
		require.NoError(t, b.Jobs[0].Definition.Indent())
		require.Greater(t, len(b.Jobs[0].Definition), DefinitionLimit)
		plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, KeepEnabled: true})
		require.NoError(t, err)
		require.Len(t, plan.Jobs[0].Definition, DefinitionLimit)
	})

	t.Run("formatted workflow at write limit", func(t *testing.T) {
		b := bundlePlanFixture(t)
		workflow, err := ParseWorkflow(b.Workflows[0].Definition)
		require.NoError(t, err)
		workflow.Steps[0].Command = "x"
		raw, err := json.Marshal(workflow)
		require.NoError(t, err)
		workflow.Steps[0].Command = strings.Repeat("x", 1+DefinitionLimit-len(raw))
		raw, err = json.Marshal(workflow)
		require.NoError(t, err)
		require.Len(t, raw, DefinitionLimit)
		b.Workflows[0].Definition = raw
		require.NoError(t, b.Workflows[0].Definition.Indent())
		require.Greater(t, len(b.Workflows[0].Definition), DefinitionLimit)
		plan, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
		require.NoError(t, err)
		require.Len(t, plan.Workflows[0].Definition, DefinitionLimit)
	})
}

func TestBundlePlanReviewFieldsAndOrder(t *testing.T) {
	b := bundlePlanFixture(t)
	var workflow WorkflowDefinition
	require.NoError(t, json.Unmarshal(b.Workflows[0].Definition, &workflow))
	workflow.Options = []byte(`{}`)
	workflow.Steps[0].Options = []byte(`{"large":9007199254740993}`)
	raw, err := json.Marshal(workflow)
	require.NoError(t, err)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &fields))
	fields["options"] = []byte(`{}`) // Preserve explicit empty options in the input bundle fixture.
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	b.Workflows[0].Definition = raw
	var job JobDefinition
	require.NoError(t, json.Unmarshal(b.Jobs[0].Definition, &job))
	job.SecretRefs = map[string]string{"service": "credential"}
	raw, err = json.Marshal(job)
	require.NoError(t, err)
	b.Jobs[0].Definition = raw
	native := BundleDefinition{UID: bundleWorkflowUID, Name: "Native", Definition: []byte(`{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"interval","interval_seconds":3600},"action":{"kind":"notify","recipient":"current-owner-or-author"},"issue":{"kind":"per-run","parent_uid":"` + bundleWorkflowUID + `","title":"Inspect"},"overlap":"allow","catchup":"all"}`)}
	b.Jobs = append(b.Jobs, native)
	target := BundleTarget{ProjectUID: b.Source.ProjectUID, IssueMappings: map[string]string{bundleTestUID: bundleWorkflowUID, bundleWorkflowUID: bundleTestUID}}
	plan, err := PlanBundle(b, target)
	require.NoError(t, err)
	require.Equal(t, []BundleReview{{Kind: "workflow", SourceUID: bundleWorkflowUID, Fields: []string{"options", "steps[0].options"}}, {Kind: "job", SourceUID: bundleTestUID, Fields: []string{"checkout_key", "secret_refs", "options"}}, {Kind: "job", SourceUID: bundleWorkflowUID, Fields: []string{"action.recipient"}}}, plan.Review)
	first, err := ParseJob(plan.Jobs[0].Definition)
	require.NoError(t, err)
	require.Equal(t, bundleWorkflowUID, first.Issue.UID)
	second, err := ParseJob(plan.Jobs[1].Definition)
	require.NoError(t, err)
	require.Equal(t, bundleTestUID, second.Issue.ParentUID)
	b.Jobs[0], b.Jobs[1] = b.Jobs[1], b.Jobs[0]
	reordered, err := PlanBundle(b, target)
	require.NoError(t, err)
	require.Equal(t, plan, reordered)
}

func TestBundlePlanRejectsUnusedIssueMapping(t *testing.T) {
	b := bundlePlanFixture(t)
	_, err := PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID, IssueMappings: map[string]string{bundleWorkflowUID: bundleTestUID}})
	require.ErrorContains(t, err, "unused issue mappings")
}

// The daemon validates inputs on every write, so a plan must reject what the
// write would reject before the CLI saves any workflow.
func TestBundlePlanValidatesInputsBeforeWrites(t *testing.T) {
	declared := `{"inputs":{"count":{"type":"int","min":1,"max":9}}}`
	plan := func(t *testing.T, workflowOptions, jobOptions string, mutate func(*JobDefinition)) (ImportPlan, error) {
		t.Helper()
		b := bundlePlanFixture(t)
		workflow, err := ParseWorkflow(b.Workflows[0].Definition)
		require.NoError(t, err)
		if workflowOptions != "" {
			workflow.Options = jsontext.Value(workflowOptions)
		}
		b.Workflows[0].Definition, err = json.Marshal(workflow)
		require.NoError(t, err)
		job, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(t, err)
		job.Options = jsontext.Value(jobOptions)
		if mutate != nil {
			mutate(&job)
		}
		b.Jobs[0].Definition, err = json.Marshal(job)
		require.NoError(t, err)
		return PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	}
	for name, tc := range map[string]struct {
		workflowOptions, jobOptions, want string
		mutate                            func(*JobDefinition)
	}{
		"undeclared fixed value":  {declared, `{"input_values":{"removed":1}}`, "removed: undeclared input", nil},
		"wrong typed fixed value": {declared, `{"input_values":{"count":"three"}}`, "count: invalid input value", nil},
		"malformed declarations":  {`{"inputs":42}`, `{}`, "inputs", nil},
		"job declares inputs":     {declared, `{"inputs":{"count":{"type":"int"}}}`, "workflow jobs cannot declare inputs", nil},
		"notify job with inputs": {"", `{"inputs":{"count":{"type":"int"}}}`, "notify jobs cannot use inputs", func(job *JobDefinition) {
			job.Action = Action{Kind: "notify", Recipient: "operator", Message: "Review"}
			job.CheckoutKey = ""
			job.Issue = &IssuePolicy{Kind: "existing", UID: bundleTestUID}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := plan(t, tc.workflowOptions, tc.jobOptions, tc.mutate)
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, tc.want)
		})
	}
	t.Run("valid fixed value keeps its bytes", func(t *testing.T) {
		got, err := plan(t, declared, `{"input_values":{"count":3}}`, nil)
		require.NoError(t, err)
		job, err := ParseJob(got.Jobs[0].Definition)
		require.NoError(t, err)
		require.JSONEq(t, `{"input_values":{"count":3}}`, string(job.Options))
	})
	t.Run("job without fixed values needs no declarations", func(t *testing.T) {
		_, err := plan(t, "", `{}`, nil)
		require.NoError(t, err)
	})
}

// Ordinary workflow writes reject null argv shapes before typed decoding turns
// them into empty strings, so a bundle must not plan them as runnable steps.
func TestBundlePlanRejectsNullWorkflowArguments(t *testing.T) {
	plan := func(definition string) (ImportPlan, error) {
		b := bundlePlanFixture(t)
		b.Workflows[0].Definition = jsontext.Value(definition)
		return PlanBundle(b, BundleTarget{ProjectUID: b.Source.ProjectUID})
	}
	for name, definition := range map[string]string{
		"null argv":         `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":null}]}`,
		"null argv element": `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf",null]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := plan(definition)
			require.ErrorIs(t, err, ErrInvalid)
		})
	}
	t.Run("empty argument keeps its value", func(t *testing.T) {
		got, err := plan(`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf",""]}]}`)
		require.NoError(t, err)
		workflow, err := ParseWorkflow(got.Workflows[0].Definition)
		require.NoError(t, err)
		require.Equal(t, []string{"printf", ""}, workflow.Steps[0].Argv)
	})
}

// The daemon refuses an execute job whose existing issue differs from its
// date-source issue. Planning compares the remapped issues, so mappings decide
// the result and unresolved refs keep the missing-mapping diagnostic.
func TestBundlePlanRejectsDateSourceMismatchAfterRemap(t *testing.T) {
	const dateSource, issueTarget = "01ARZ3NDEKTSV4RRFFQ69G5FB1", "01ARZ3NDEKTSV4RRFFQ69G5FB2"
	const first, second = "01ARZ3NDEKTSV4RRFFQ69G5FB3", "01ARZ3NDEKTSV4RRFFQ69G5FB4"
	const otherProject = "01ARZ3NDEKTSV4RRFFQ69G5FB5"
	plan := func(t *testing.T, target BundleTarget, mutate func(*JobDefinition)) (ImportPlan, error) {
		t.Helper()
		b := bundlePlanFixture(t)
		job, err := ParseJob(b.Jobs[0].Definition)
		require.NoError(t, err)
		job.Trigger.IssueUID, job.Issue.UID = dateSource, issueTarget
		if mutate != nil {
			mutate(&job)
		}
		b.Jobs[0].Definition, err = json.Marshal(job)
		require.NoError(t, err)
		if target.ProjectUID == "" {
			target.ProjectUID = b.Source.ProjectUID
		}
		return PlanBundle(b, target)
	}
	notify := func(job *JobDefinition) {
		job.Action = Action{Kind: "notify", Recipient: "operator", Message: "Review"}
		job.CheckoutKey = ""
	}
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("differs after remap keep enabled %t", keep), func(t *testing.T) {
			_, err := plan(t, BundleTarget{ProjectUID: otherProject, KeepEnabled: keep, IssueMappings: map[string]string{dateSource: first, issueTarget: second}}, nil)
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, "issue target differs from date source")
			require.ErrorContains(t, err, bundleTestUID, "the error names the bundled job")
		})
	}
	t.Run("same project mismatch", func(t *testing.T) {
		_, err := plan(t, BundleTarget{}, nil)
		require.ErrorContains(t, err, "issue target differs from date source")
	})
	t.Run("unmapped refs report missing mappings", func(t *testing.T) {
		_, err := plan(t, BundleTarget{ProjectUID: otherProject}, nil)
		require.ErrorContains(t, err, "missing issue mappings: "+dateSource+", "+issueTarget)
	})
	for name, tc := range map[string]struct {
		mappings map[string]string
		mutate   func(*JobDefinition)
	}{
		"equal sources":               {map[string]string{dateSource: first}, func(job *JobDefinition) { job.Issue.UID = dateSource }},
		"distinct sources one target": {map[string]string{dateSource: first, issueTarget: first}, nil},
		"notify may differ":           {map[string]string{dateSource: first, issueTarget: second}, notify},
		"per-run issue":               {map[string]string{dateSource: first}, func(job *JobDefinition) { job.Issue = &IssuePolicy{Kind: "per-run", Title: "Review"} }},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := plan(t, BundleTarget{ProjectUID: otherProject, IssueMappings: tc.mappings}, tc.mutate)
			require.NoError(t, err)
			job, err := ParseJob(got.Jobs[0].Definition)
			require.NoError(t, err)
			require.Equal(t, first, job.Trigger.IssueUID)
		})
	}
}
