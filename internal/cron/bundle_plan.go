package cron

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// BundleTarget fixes the destination and explicit issue mappings before writes.
// Explicit mappings override retention when copying within the source project.
type BundleTarget struct {
	ProjectUID    string
	IssueMappings map[string]string
	KeepEnabled   bool
}

// PlannedDefinition pairs source provenance with an independent destination UID.
type PlannedDefinition struct {
	SourceUID string `json:"source_uid"`
	BundleDefinition
}

// BundleReview names runtime-local fields whose meaning may differ at the target.
type BundleReview struct {
	Kind      string   `json:"kind"`
	SourceUID string   `json:"source_uid"`
	Fields    []string `json:"fields"`
}

// ImportPlan contains current-rule-validated definitions in stable write order.
type ImportPlan struct {
	Workflows   []PlannedDefinition
	Jobs        []PlannedDefinition
	Review      []BundleReview
	KeepEnabled bool
}

// PlanBundle remaps only modeled references and disables jobs unless requested.
// It expects a validated bundle and never changes the input, consults runtime state, or grants write authority.
func PlanBundle(b Bundle, target BundleTarget) (ImportPlan, error) {
	plan := ImportPlan{Workflows: []PlannedDefinition{}, Jobs: []PlannedDefinition{}, Review: []BundleReview{}, KeepEnabled: target.KeepEnabled}
	if !validUID(target.ProjectUID) {
		return plan, invalid("invalid target project UID")
	}
	for from, to := range target.IssueMappings {
		if !validUID(from) || !validUID(to) {
			return plan, invalid("invalid issue mapping UID")
		}
	}
	destination := func(source string) (string, error) {
		if !validUID(source) {
			return "", invalid("invalid source definition UID")
		}
		return uid.FromStableSeed([]byte("kata-cron-copy\x00"+source+"\x00"+target.ProjectUID), uid.MustTime(source))
	}
	workflows := map[string]string{}
	workflowOptions := map[string][]byte{}
	ordered := func(entries []BundleDefinition) []BundleDefinition {
		entriesCopy := slices.Clone(entries)
		slices.SortFunc(entriesCopy, func(a, b BundleDefinition) int { return strings.Compare(a.UID, b.UID) })
		return entriesCopy
	}
	for _, entry := range ordered(b.Workflows) {
		workflow, err := entry.DecodeWorkflow()
		if err != nil {
			return plan, err
		}
		if err := workflow.Validate(); err != nil {
			return plan, err
		}
		if err := ValidateWorkflowInputs(workflow.Options); err != nil {
			return plan, err
		}
		workflowOptions[entry.UID] = workflow.Options
		id, err := destination(entry.UID)
		if err != nil {
			return plan, err
		}
		workflows[entry.UID] = id
		item := PlannedDefinition{SourceUID: entry.UID, BundleDefinition: entry}
		item.UID = id
		item.Name = strings.TrimSpace(entry.Name)
		item.Definition, err = json.Marshal(workflow, json.Deterministic(true))
		if err != nil {
			return plan, err
		}
		plan.Workflows = append(plan.Workflows, item)
		fields := []string{}
		if len(workflow.Options) > 0 {
			fields = append(fields, "options")
		}
		for i, step := range workflow.Steps {
			if len(step.Options) > 0 {
				fields = append(fields, fmt.Sprintf("steps[%d].options", i))
			}
		}
		if len(fields) > 0 {
			plan.Review = append(plan.Review, BundleReview{"workflow", entry.UID, fields})
		}
	}
	missing := map[string]bool{}
	used := map[string]bool{}
	// A mismatch between unresolved refs may disappear once they are mapped, so
	// it is reported only after the mapping diagnostics.
	var dateSourceErr error
	remapIssue := func(ref *string) {
		if *ref == "" {
			return
		}
		if mapped, ok := target.IssueMappings[*ref]; ok {
			used[*ref] = true
			*ref = mapped
			return
		}
		if target.ProjectUID != b.Source.ProjectUID {
			missing[*ref] = true
		}
	}
	for _, entry := range ordered(b.Jobs) {
		// Decode allocates independent pointers, maps and raw option buffers.
		job, err := entry.DecodeJob()
		if err != nil {
			return plan, err
		}
		sourceWorkflow := job.Action.WorkflowUID
		if job.Action.WorkflowUID != "" {
			mapped, ok := workflows[job.Action.WorkflowUID]
			if !ok {
				return plan, invalid("bundle is missing workflow " + job.Action.WorkflowUID)
			}
			job.Action.WorkflowUID = mapped
		}
		remapIssue(&job.Trigger.IssueUID)
		if job.Issue != nil {
			remapIssue(&job.Issue.UID)
			remapIssue(&job.Issue.ParentUID)
		}
		if err := ValidateIssueDateSource(job); err != nil && dateSourceErr == nil {
			dateSourceErr = fmt.Errorf("job %s: %w", entry.UID, err)
		}
		job.Enabled = job.Enabled && target.KeepEnabled
		if err := job.Validate(); err != nil {
			return plan, err
		}
		// Match the write handler: fixed values are checked against the bundled workflow's declarations.
		if err := ValidateJobInputEligibility(job); err != nil {
			return plan, err
		}
		var declared []byte
		if sourceWorkflow != "" && HasFixedInputs(job.Options) {
			declared = workflowOptions[sourceWorkflow]
			if declared == nil {
				declared = []byte(`{}`)
			}
		}
		if err := ValidateInputs(job.Options, job.Action.WorkflowUID, declared); err != nil {
			return plan, err
		}
		raw, err := json.Marshal(job, json.Deterministic(true))
		if err != nil {
			return plan, err
		}
		id, err := destination(entry.UID)
		if err != nil {
			return plan, err
		}
		item := PlannedDefinition{SourceUID: entry.UID, BundleDefinition: entry}
		item.UID = id
		item.Name = strings.TrimSpace(entry.Name)
		item.Definition = raw
		plan.Jobs = append(plan.Jobs, item)
		fields := []string{}
		if job.Action.Recipient != "" {
			fields = append(fields, "action.recipient")
		}
		if job.CheckoutKey != "" {
			fields = append(fields, "checkout_key")
		}
		if len(job.SecretRefs) > 0 {
			fields = append(fields, "secret_refs")
		}
		if len(job.Options) > 0 {
			fields = append(fields, "options")
		}
		if len(fields) > 0 {
			plan.Review = append(plan.Review, BundleReview{"job", entry.UID, fields})
		}
	}
	unused := []string{}
	for ref := range target.IssueMappings {
		if !used[ref] {
			unused = append(unused, ref)
		}
	}
	if len(unused) > 0 {
		slices.Sort(unused)
		return plan, invalid("unused issue mappings: " + strings.Join(unused, ", "))
	}
	if len(missing) > 0 {
		refs := make([]string, 0, len(missing))
		for ref := range missing {
			refs = append(refs, ref)
		}
		slices.Sort(refs)
		return plan, invalid("missing issue mappings: " + strings.Join(refs, ", "))
	}
	if dateSourceErr != nil {
		return plan, dateSourceErr
	}
	return plan, nil
}
