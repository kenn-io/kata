package cron

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

// BundleDaemon preserves raw API documents and the calling client's authority.
type BundleDaemon interface {
	Read(ctx context.Context, projectID int64, kind, uid string) (int, []byte, error)
	Put(ctx context.Context, projectID int64, kind, uid string, body BundlePutBody) (int, []byte, error)
}

// NewBundleDaemon adapts a generated Kata API client for bundle export and import.
func NewBundleDaemon(client *generated.Client) BundleDaemon {
	return clientBundleDaemon{client: client}
}

type clientBundleDaemon struct{ client *generated.Client }

func (d clientBundleDaemon) Read(ctx context.Context, projectID int64, kind, id string) (int, []byte, error) {
	if kind == "job" {
		if id == "" {
			r, err := d.client.ListCronJobsWithResponse(ctx, &generated.ListCronJobsRequestOptions{PathParams: &generated.ListCronJobsPath{ProjectID: projectID}})
			if r != nil {
				return r.StatusCode, r.Body, nil
			}
			return 0, nil, err
		}
		r, err := d.client.ShowCronJobWithResponse(ctx, &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: projectID, CronUID: id}})
		if r != nil {
			return r.StatusCode, r.Body, nil
		}
		return 0, nil, err
	}
	if id == "" {
		r, err := d.client.ListCronWorkflowsWithResponse(ctx, &generated.ListCronWorkflowsRequestOptions{PathParams: &generated.ListCronWorkflowsPath{ProjectID: projectID}})
		if r != nil {
			return r.StatusCode, r.Body, nil
		}
		return 0, nil, err
	}
	r, err := d.client.ShowCronWorkflowWithResponse(ctx, &generated.ShowCronWorkflowRequestOptions{PathParams: &generated.ShowCronWorkflowPath{ProjectID: projectID, CronUID: id}})
	if r != nil {
		return r.StatusCode, r.Body, nil
	}
	return 0, nil, err
}

func (d clientBundleDaemon) Put(ctx context.Context, projectID int64, kind, id string, body BundlePutBody) (int, []byte, error) {
	var expected *string
	if body.Expected != "" {
		expected = &body.Expected
	}
	if kind == "job" {
		var definition generated.CronJobDefinition
		if err := json.Unmarshal(body.Definition, &definition); err != nil {
			return 0, nil, err
		}
		r, err := d.client.ReplaceCronJobWithResponse(ctx, &generated.ReplaceCronJobRequestOptions{
			PathParams: &generated.ReplaceCronJobPath{ProjectID: projectID, CronUID: id},
			Body:       &generated.ReplaceCronJobBody{Actor: &body.Actor, Name: body.Name, Definition: definition, ExpectedEventUID: expected},
		})
		if r != nil {
			return r.StatusCode, r.Body, nil
		}
		return 0, nil, err
	}
	var definition generated.CronWorkflowDefinition
	if err := json.Unmarshal(body.Definition, &definition); err != nil {
		return 0, nil, err
	}
	r, err := d.client.ReplaceCronWorkflowWithResponse(ctx, &generated.ReplaceCronWorkflowRequestOptions{
		PathParams: &generated.ReplaceCronWorkflowPath{ProjectID: projectID, CronUID: id},
		Body:       &generated.ReplaceCronWorkflowBody{Actor: &body.Actor, Name: body.Name, Definition: definition, ExpectedEventUID: expected},
	})
	if r != nil {
		return r.StatusCode, r.Body, nil
	}
	return 0, nil, err
}

// BundleProject identifies archive provenance or an import destination.
type BundleProject struct {
	ID        int64
	UID, Name string
}

// BundlePutBody carries a complete definition and optional compare-and-swap revision.
type BundlePutBody struct {
	Actor      string         `json:"actor"`
	Name       string         `json:"name"`
	Definition jsontext.Value `json:"definition"`
	Expected   string         `json:"expected_event_uid,omitempty"`
}

// BundleSelection chooses live definitions and their workflow dependencies.
type BundleSelection struct {
	Jobs, Workflows []string
	All             bool
}

// Normalize validates and canonicalizes full UID selectors in place.
func (s *BundleSelection) Normalize() error {
	if s.All && len(s.Jobs)+len(s.Workflows) > 0 || !s.All && len(s.Jobs)+len(s.Workflows) == 0 {
		return bundleValidationError("select jobs and/or workflows, or all alone")
	}
	for _, list := range [][]string{s.Jobs, s.Workflows} {
		for i := range list {
			id, ok := uid.Normalize(list[i])
			if !ok {
				return bundleValidationError("cron identity must be a 26-character ULID")
			}
			list[i] = id
		}
	}
	return nil
}

// NormalizeBundleIssueMappings canonicalizes source issue UIDs, trims target
// references, and rejects empty targets or conflicting mappings for one source.
func NormalizeBundleIssueMappings(pairs [][2]string) (map[string]string, error) {
	refs := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		source, ok := uid.Normalize(pair[0])
		if !ok {
			return nil, bundleValidationError("cron identity must be a 26-character ULID")
		}
		ref := strings.TrimSpace(pair[1])
		if ref == "" {
			return nil, bundleValidationError("issue mapping target reference must not be empty")
		}
		if old, exists := refs[source]; exists && old != ref {
			return nil, bundleValidationError("conflicting issue mappings for " + source)
		}
		refs[source] = ref
	}
	return refs, nil
}

// BundleImportOptions controls replacement, prediction, and write attribution.
type BundleImportOptions struct {
	Replace, DryRun bool
	Actor           string
}

// BundleValidationError identifies a rejected bundle operation.
type BundleValidationError struct{ Message string }

func (e *BundleValidationError) Error() string   { return e.Message }
func bundleValidationError(message string) error { return &BundleValidationError{Message: message} }

// BundleResponseError retains daemon response evidence for client-specific errors.
type BundleResponseError struct {
	Status  int
	Body    []byte
	Code    string
	Message string
}

func newBundleResponseError(status int, raw []byte) *BundleResponseError {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return &BundleResponseError{
		Status:  status,
		Body:    raw,
		Code:    envelope.Error.Code,
		Message: envelope.Error.Message,
	}
}

func (e *BundleResponseError) Error() string {
	if e.Code != "" && e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return fmt.Sprintf("daemon request failed (HTTP %d %s)", e.Status, http.StatusText(e.Status))
}

func bundleResponseError(status int, raw []byte) error {
	if status < 200 || status >= 300 {
		return newBundleResponseError(status, raw)
	}
	return nil
}

type bundleRecord struct {
	UID                string         `json:"uid"`
	ProjectID          int64          `json:"project_id"`
	Name               string         `json:"name"`
	DefinitionEventUID string         `json:"definition_event_uid"`
	DeletedAt          *time.Time     `json:"deleted_at,omitempty"`
	Definition         jsontext.Value `json:"definition"`
}

type bundleResponse struct {
	Jobs             []bundleRecord `json:"jobs"`
	Workflows        []bundleRecord `json:"workflows"`
	Job              bundleRecord   `json:"job"`
	Workflow         bundleRecord   `json:"workflow"`
	HeldWorkflowUIDs []string       `json:"held_workflow_uids"`
}

func fetchBundleResponse(ctx context.Context, d BundleDaemon, projectID int64, kind, id string) (bundleResponse, error) {
	status, raw, err := d.Read(ctx, projectID, kind, id)
	if err != nil {
		return bundleResponse{}, err
	}
	if err := bundleResponseError(status, raw); err != nil {
		return bundleResponse{}, err
	}
	var out bundleResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return bundleResponse{}, fmt.Errorf("decode %s response: %w", kind, err)
	}
	return out, nil
}

func showBundleRecord(ctx context.Context, d BundleDaemon, projectID int64, kind, id string) ([]bundleRecord, error) {
	response, err := fetchBundleResponse(ctx, d, projectID, kind, id)
	if err != nil {
		return nil, err
	}
	if kind == "job" {
		return []bundleRecord{response.Job}, nil
	}
	return []bundleRecord{response.Workflow}, nil
}

// ExportBundle collects selected definitions and their workflow closure in stable order.
// With All, callers must first confirm that the daemon reports held workflows
// (API 0.112.0), because an older list omits them silently.
func ExportBundle(ctx context.Context, d BundleDaemon, project BundleProject, selection BundleSelection) (Bundle, error) {
	bundle := Bundle{
		Format:    "kata.cron.bundle",
		Version:   1,
		Source:    BundleSource{ProjectUID: project.UID, ProjectName: project.Name, ExportedAt: time.Now().UTC().Format(time.RFC3339Nano)},
		Workflows: []BundleDefinition{},
		Jobs:      []BundleDefinition{},
	}
	jobs, workflows := map[string]BundleDefinition{}, map[string]BundleDefinition{}
	add := func(kind string, records []bundleRecord) error {
		for _, rec := range records {
			if rec.DeletedAt != nil {
				return bundleValidationError(fmt.Sprintf("cannot export deleted %s %s", kind, rec.UID))
			}
			entry := BundleDefinition{UID: rec.UID, Name: rec.Name, Definition: rec.Definition}
			if kind == "job" {
				jobs[entry.UID] = entry
			} else {
				workflows[entry.UID] = entry
			}
			if len(jobs)+len(workflows) > BundleMaxDefinitions {
				return bundleValidationError(fmt.Sprintf("bundle exceeds %d definitions", BundleMaxDefinitions))
			}
		}
		return nil
	}
	for _, group := range []struct {
		kind string
		ids  []string
	}{{"workflow", selection.Workflows}, {"job", selection.Jobs}} {
		if selection.All {
			response, err := fetchBundleResponse(ctx, d, project.ID, group.kind, "")
			if err != nil {
				return bundle, err
			}
			if len(response.HeldWorkflowUIDs) > 0 {
				return bundle, bundleValidationError(fmt.Sprintf(
					"cannot export all: the project has held legacy workflows that the export would omit: %s; replace each with a supported definition as described under \"Held legacy workflows\" in the Cron reference, or export selected definitions (--job/--workflow or job_uids/workflow_uids)",
					strings.Join(response.HeldWorkflowUIDs, ", "),
				))
			}
			records := response.Workflows
			if group.kind == "job" {
				records = response.Jobs
			}
			if err := add(group.kind, records); err != nil {
				return bundle, err
			}
			continue
		}
		seen := map[string]bool{}
		for _, id := range group.ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			records, err := showBundleRecord(ctx, d, project.ID, group.kind, id)
			if err != nil {
				return bundle, err
			}
			if err := add(group.kind, records); err != nil {
				return bundle, err
			}
		}
	}
	// Sort before dependency reads so the first reported failure is stable.
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		job, err := jobs[id].DecodeJob()
		if err != nil {
			return bundle, fmt.Errorf("job %s: %w", id, err)
		}
		if job.Version != 1 {
			return bundle, bundleValidationError(fmt.Sprintf("job %s: unsupported job version", id))
		}
		ref := job.Action.WorkflowUID
		if ref == "" {
			continue
		}
		if _, ok := workflows[ref]; ok {
			continue
		}
		records, err := showBundleRecord(ctx, d, project.ID, "workflow", ref)
		if err != nil {
			return bundle, err
		}
		if err := add("workflow", records); err != nil {
			return bundle, err
		}
	}
	for _, entry := range workflows {
		bundle.Workflows = append(bundle.Workflows, entry)
	}
	for _, entry := range jobs {
		bundle.Jobs = append(bundle.Jobs, entry)
	}
	for _, entries := range [][]BundleDefinition{bundle.Workflows, bundle.Jobs} {
		slices.SortFunc(entries, func(a, b BundleDefinition) int { return strings.Compare(a.UID, b.UID) })
	}
	return bundle, bundle.Validate()
}

// BundleImportItem reports one attempted definition in import order.
type BundleImportItem struct {
	Kind      string `json:"kind"`
	SourceUID string `json:"source_uid"`
	UID       string `json:"uid"`
	Name      string `json:"name"`
	Outcome   string `json:"outcome"`
}

// BundleImportReport retains completed items when an import stops.
type BundleImportReport struct {
	Target struct {
		UID  string `json:"project_uid"`
		Name string `json:"project_name"`
	} `json:"target"`
	Items  []BundleImportItem `json:"items"`
	Review []BundleReview     `json:"review"`
	DryRun bool               `json:"dry_run"`
	Note   string             `json:"note,omitempty"`
	Error  string             `json:"error,omitempty"`
}

// ImportBundle writes workflows before jobs and stops at the first unresolved result.
func ImportBundle(ctx context.Context, d BundleDaemon, project BundleProject, plan ImportPlan, o BundleImportOptions) (BundleImportReport, error) {
	report := BundleImportReport{Items: []BundleImportItem{}, Review: plan.Review, DryRun: o.DryRun}
	report.Target.UID = project.UID
	report.Target.Name = project.Name
	if o.DryRun {
		report.Note = "Predicted from current reads; spoke projections may be stale. Authorization, live dependencies, lifecycle and CAS are checked on writes."
	}
	for _, group := range []struct {
		kind    string
		entries []PlannedDefinition
	}{{"workflow", plan.Workflows}, {"job", plan.Jobs}} {
		for _, entry := range group.entries {
			outcome, writeErr := o.importItem(ctx, d, project, group.kind, entry, plan.KeepEnabled)
			report.Items = append(report.Items, BundleImportItem{group.kind, entry.SourceUID, entry.UID, entry.Name, outcome})
			if writeErr != nil {
				report.Error = writeErr.Error()
				return report, writeErr
			}
		}
	}
	return report, nil
}

// BundleDefinitionsEqual ignores object key order while preserving numeric tokens and array order.
func BundleDefinitionsEqual(a, b jsontext.Value) (bool, error) {
	left, err := json.Marshal(a, jsontext.ReorderRawObjects(true))
	if err != nil {
		return false, err
	}
	right, err := json.Marshal(b, jsontext.ReorderRawObjects(true))
	if err != nil {
		return false, err
	}
	return bytes.Equal(left, right), nil
}

func (o BundleImportOptions) importItem(ctx context.Context, d BundleDaemon, project BundleProject, kind string, entry PlannedDefinition, keepEnabled bool) (string, error) {
	var current bundleRecord
	if o.DryRun {
		status, raw, err := d.Read(ctx, project.ID, kind, entry.UID)
		if err != nil {
			return "failed", err
		}
		if err := bundleResponseError(status, raw); err != nil {
			if response, ok := errors.AsType[*BundleResponseError](err); ok && response.Status == http.StatusNotFound && response.Code == "not_found" {
				return "created", nil
			}
			return "failed", err
		}
		var envelope map[string]jsontext.Value
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return "failed", err
		}
		if err := json.Unmarshal(envelope[kind], &current); err != nil {
			return "failed", err
		}
	} else {
		status, raw, err := putBundleRecord(ctx, d, project, kind, entry, o.Actor, "")
		if err != nil {
			return "uncertain", err
		}
		if status >= 200 && status < 300 {
			if err := confirmBundleWriteUID(raw, kind, entry.UID); err != nil {
				return "uncertain", err
			}
			return "created", nil
		}
		if status != http.StatusConflict {
			return bundleImportErrorOutcome(status), bundleResponseError(status, raw)
		}
		var envelope struct {
			Error struct {
				Code string `json:"code"`
				Data struct {
					Current jsontext.Value `json:"current"`
				} `json:"data"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return "failed", err
		}
		if envelope.Error.Code != "cron_conflict" {
			return "failed", bundleResponseError(status, raw)
		}
		if err := json.Unmarshal(envelope.Error.Data.Current, &current); err != nil {
			return "conflict", bundleValidationError("conflict response has no authoritative current definition")
		}
	}
	if err := validateBundleCurrent(current, project, kind, entry.UID); err != nil {
		return "conflict", err
	}
	if current.DeletedAt != nil {
		return "tombstoned", bundleValidationError("target " + kind + " is tombstoned; restore it explicitly")
	}

	// Existing jobs retain their destination state unless both options request
	// the source state. Keep opaque fields as raw JSON for exact comparison.
	if kind == "job" && (!o.Replace || !keepEnabled) {
		planned := make(map[string]jsontext.Value)
		var existing map[string]jsontext.Value
		if err := json.Unmarshal(entry.Definition, &planned); err != nil {
			return "conflict", err
		}
		if err := json.Unmarshal(current.Definition, &existing); err != nil {
			return "conflict", err
		}
		if len(existing["enabled"]) > 0 {
			planned["enabled"] = existing["enabled"]
		}
		effective, err := json.Marshal(planned)
		if err != nil {
			return "conflict", err
		}
		entry.Definition = effective
	}
	equal, err := BundleDefinitionsEqual(current.Definition, entry.Definition)
	if err != nil {
		return "conflict", err
	}
	if strings.TrimSpace(current.Name) == entry.Name && equal {
		return "unchanged", nil
	}
	if !o.Replace {
		return "conflict", bundleValidationError("target " + kind + " differs; rerun with replace enabled to update it")
	}
	if o.DryRun {
		return "replaced", nil
	}
	status, raw, err := putBundleRecord(ctx, d, project, kind, entry, o.Actor, current.DefinitionEventUID)
	if err != nil {
		return "uncertain", err
	}
	if err := bundleResponseError(status, raw); err != nil {
		return bundleImportErrorOutcome(status), err
	}
	if err := confirmBundleWriteUID(raw, kind, entry.UID); err != nil {
		return "uncertain", err
	}
	return "replaced", nil
}

func bundleImportErrorOutcome(status int) string {
	if status >= 500 {
		return "uncertain"
	}
	if status == http.StatusConflict {
		return "conflict"
	}
	return "failed"
}

func putBundleRecord(ctx context.Context, d BundleDaemon, project BundleProject, kind string, entry PlannedDefinition, actor, expected string) (int, []byte, error) {
	return d.Put(ctx, project.ID, kind, entry.UID, BundlePutBody{Actor: actor, Name: entry.Name, Definition: entry.Definition, Expected: expected})
}

func validateBundleCurrent(current bundleRecord, project BundleProject, kind, expectedUID string) error {
	if current.UID != expectedUID || current.ProjectID != project.ID || !validUID(current.DefinitionEventUID) {
		return fmt.Errorf("current %s identity does not match destination", kind)
	}
	if current.DeletedAt != nil {
		return nil
	}
	if current.Definition.Kind() != '{' {
		return fmt.Errorf("current %s definition must be an object", kind)
	}
	return nil
}

func confirmBundleWriteUID(raw []byte, kind, expectedUID string) error {
	var envelope map[string]jsontext.Value
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("invalid cron write response; outcome is uncertain: %w", err)
	}
	var current struct {
		UID string `json:"uid"`
	}
	if err := json.Unmarshal(envelope[kind], &current); err != nil || current.UID != expectedUID {
		return fmt.Errorf("incomplete cron write response; outcome is uncertain")
	}
	return nil
}
