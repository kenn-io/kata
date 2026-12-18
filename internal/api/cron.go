package api

import (
	"encoding/json/jsontext"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// CronDispatchAPIMinVersion is the first daemon API version with dispatch explanations.
const CronDispatchAPIMinVersion = "0.118.0"

// CronJobDefinition is the portable job document exposed by the API.
type CronJobDefinition struct {
	Version        int               `json:"version"`
	Kind           string            `json:"kind"`
	Enabled        bool              `json:"enabled"`
	Trigger        cron.Trigger      `json:"trigger"`
	Action         cron.Action       `json:"action"`
	CheckoutKey    string            `json:"checkout_key,omitempty"`
	Issue          *cron.IssuePolicy `json:"issue,omitempty"`
	Overlap        string            `json:"overlap"`
	Catchup        string            `json:"catchup"`
	GraceSeconds   int64             `json:"grace_seconds,omitzero"`
	TimeoutSeconds int64             `json:"timeout_seconds,omitzero"`
	SecretRefs     map[string]string `json:"secret_refs,omitempty"`
	Options        JSONRawObject     `json:"options,omitempty"`
}

// CronWorkflowStep is a portable command, argv, or prompt step with dependency keys.
type CronWorkflowStep struct {
	Key     string        `json:"key"`
	Kind    string        `json:"kind"`
	Command string        `json:"command,omitempty"`
	Argv    []string      `json:"argv,omitempty"`
	Prompt  string        `json:"prompt,omitempty"`
	After   []string      `json:"after,omitempty"`
	Retries int           `json:"retries,omitzero"`
	Options JSONRawObject `json:"options,omitempty"`
}

// CronWorkflowDefinition is the portable ordered workflow document exposed by the API.
type CronWorkflowDefinition struct {
	About   string             `json:"about,omitempty"`
	Input   string             `json:"input,omitempty"`
	Options JSONRawObject      `json:"options,omitempty"`
	Version int                `json:"version"`
	Steps   []CronWorkflowStep `json:"steps"`
}

// Native converts the API document to its domain representation.
func (value CronJobDefinition) Native() cron.JobDefinition {
	return cron.JobDefinition{Version: value.Version, Kind: value.Kind, Enabled: value.Enabled, Trigger: value.Trigger, Action: value.Action, CheckoutKey: value.CheckoutKey, Issue: value.Issue, Overlap: value.Overlap, Catchup: value.Catchup, GraceSeconds: value.GraceSeconds, TimeoutSeconds: value.TimeoutSeconds, SecretRefs: value.SecretRefs, Options: jsontext.Value(value.Options)}
}

// CronJobDefinitionFrom converts a storage value to its API representation.
func CronJobDefinitionFrom(value cron.JobDefinition) CronJobDefinition {
	return CronJobDefinition{Version: value.Version, Kind: value.Kind, Enabled: value.Enabled, Trigger: value.Trigger, Action: value.Action, CheckoutKey: value.CheckoutKey, Issue: value.Issue, Overlap: value.Overlap, Catchup: value.Catchup, GraceSeconds: value.GraceSeconds, TimeoutSeconds: value.TimeoutSeconds, SecretRefs: value.SecretRefs, Options: JSONRawObject(value.Options)}
}

// Native converts the API document to its domain representation.
func (value CronWorkflowDefinition) Native() cron.WorkflowDefinition {
	steps := make([]cron.WorkflowStep, 0, len(value.Steps))
	for _, step := range value.Steps {
		steps = append(steps, cron.WorkflowStep{Key: step.Key, Kind: step.Kind, Command: step.Command, Argv: step.Argv, Prompt: step.Prompt, After: step.After, Retries: step.Retries, Options: jsontext.Value(step.Options)})
	}
	return cron.WorkflowDefinition{Version: value.Version, About: value.About, Input: value.Input, Options: jsontext.Value(value.Options), Steps: steps}
}

// CronWorkflowDefinitionFrom converts a storage value to its API representation.
func CronWorkflowDefinitionFrom(value cron.WorkflowDefinition) CronWorkflowDefinition {
	steps := make([]CronWorkflowStep, 0, len(value.Steps))
	for _, step := range value.Steps {
		steps = append(steps, CronWorkflowStep{Key: step.Key, Kind: step.Kind, Command: step.Command, Argv: step.Argv, Prompt: step.Prompt, After: step.After, Retries: step.Retries, Options: JSONRawObject(step.Options)})
	}
	return CronWorkflowDefinition{Version: value.Version, About: value.About, Input: value.Input, Options: JSONRawObject(value.Options), Steps: steps}
}

// CronJob combines job identity and revision with its portable definition.
type CronJob struct {
	db.CronDefinition
	Definition CronJobDefinition `json:"definition"`
	UpdatedBy  *string           `json:"updated_by" doc:"Actor of the winning definition event, or null when that event is not held locally."`
	Delivery   *CronJobDelivery  `json:"delivery,omitempty"`
}

// CronWorkflow combines workflow identity and revision with its portable definition.
type CronWorkflow struct {
	db.CronDefinition
	Definition CronWorkflowDefinition `json:"definition"`
	UpdatedBy  *string                `json:"updated_by" doc:"Actor of the winning definition event, or null when that event is not held locally."`
}

// CronJobFrom converts a storage value to its API representation.
func CronJobFrom(value db.CronJob) CronJob {
	identity := value.CronDefinition
	// The API value holds the editor once, as the top-level field. The embedded
	// storage copy is not part of the wire contract, so clear it to keep the
	// value equal to its own JSON round trip.
	identity.UpdatedBy = nil
	return CronJob{CronDefinition: identity, Definition: CronJobDefinitionFrom(value.Definition), UpdatedBy: value.UpdatedBy}
}

// CronWorkflowFrom converts a storage value to its API representation.
func CronWorkflowFrom(value db.CronWorkflow) CronWorkflow {
	identity := value.CronDefinition
	// See CronJobFrom: the editor lives only in the top-level API field.
	identity.UpdatedBy = nil
	return CronWorkflow{identity, CronWorkflowDefinitionFrom(value.Definition), value.UpdatedBy}
}

// CronDefinitionRequest addresses one project-scoped definition.
type CronDefinitionRequest struct {
	ProjectID int64  `path:"project_id"`
	UID       string `path:"cron_uid"`
}

// ListCronDefinitionsRequest selects a project definition catalog.
type ListCronDefinitionsRequest struct {
	ProjectID      int64 `path:"project_id"`
	IncludeDeleted bool  `query:"include_deleted"`
}

// ListCronJobsRequest selects project jobs by the status of their latest run
// and optional projections.
type ListCronJobsRequest struct {
	ListCronDefinitionsRequest
	CronJobStatusFilter
	Include string `query:"include"`
}

// Resolve preserves repeated status parameters and rejects empty or malformed values.
func (in *ListCronJobsRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	return in.resolve(q)
}

// CronDefinitionActionBody attributes a lifecycle change and supplies its expected revision.
type CronDefinitionActionBody struct {
	Actor            string `json:"actor,omitempty"`
	ExpectedEventUID string `json:"expected_event_uid"`
}

// CronDefinitionActionRequest addresses an attributed definition lifecycle change.
type CronDefinitionActionRequest struct {
	CronDefinitionRequest
	Body CronDefinitionActionBody
}

// CronJobActionRequest addresses a job lifecycle change, which a push
// enrollment may authorize.
type CronJobActionRequest struct {
	Authorization string `header:"Authorization"`
	CronDefinitionActionRequest
}

// CronJobEnabledActionBody changes enabled without requiring a full definition.
type CronJobEnabledActionBody struct {
	Actor            string `json:"actor,omitempty"`
	ExpectedEventUID string `json:"expected_event_uid,omitempty"`
}

// CronJobEnabledActionRequest addresses an attributed pause or resume.
type CronJobEnabledActionRequest struct {
	Authorization string `header:"Authorization"`
	CronDefinitionRequest
	Body *CronJobEnabledActionBody
}

// CronJobResumeBody optionally discards scheduled backlog under retained CAS.
type CronJobResumeBody struct {
	Actor            string `json:"actor,omitempty"`
	ExpectedEventUID string `json:"expected_event_uid,omitempty"`
	DiscardMissed    bool   `json:"discard_missed,omitempty"`
}

// CronJobResumeRequest addresses an attributed resume with optional discard.
type CronJobResumeRequest struct {
	Authorization string `header:"Authorization"`
	CronDefinitionRequest
	Body *CronJobResumeBody `required:"false"`
}

// PutCronJobBody carries a job definition and optional replacement precondition.
type PutCronJobBody struct {
	Actor            string            `json:"actor,omitempty"`
	Name             string            `json:"name"`
	Definition       CronJobDefinition `json:"definition"`
	ExpectedEventUID string            `json:"expected_event_uid,omitempty"`
}

// PutCronWorkflowBody carries a workflow definition and optional replacement precondition.
type PutCronWorkflowBody struct {
	Actor            string                 `json:"actor,omitempty"`
	Name             string                 `json:"name"`
	Definition       CronWorkflowDefinition `json:"definition"`
	ExpectedEventUID string                 `json:"expected_event_uid,omitempty"`
}

// CreateCronJobRequest creates a definition in the selected project.
type CreateCronJobRequest struct {
	Authorization string `header:"Authorization"`
	ProjectID     int64  `path:"project_id"`
	Body          PutCronJobBody
}

// ReplaceCronJobRequest replaces one job at its expected definition event.
type ReplaceCronJobRequest struct {
	CreateCronJobRequest
	UID string `path:"cron_uid"`
}

// CreateCronWorkflowRequest creates a workflow in the selected project.
type CreateCronWorkflowRequest struct {
	ProjectID int64 `path:"project_id"`
	Body      PutCronWorkflowBody
}

// ReplaceCronWorkflowRequest replaces one workflow at its expected definition event.
type ReplaceCronWorkflowRequest struct {
	CreateCronWorkflowRequest
	UID string `path:"cron_uid"`
}

// CronJobResponse returns the job and events committed by its mutation.
type CronJobResponse struct {
	Body struct {
		Job      CronJob       `json:"job"`
		Passover *CronPassover `json:"passover"`
		Events   []db.Event    `json:"events,omitempty"`
	}
}

// ShowCronJobResponse is a job read with its latest run. Mutation responses
// omit the run so they never report a stale or missing one.
type ShowCronJobResponse struct {
	Body struct {
		Job      CronJob       `json:"job"`
		Passover *CronPassover `json:"passover"`
		LastRun  *CronLastRun  `json:"last_run" doc:"The job's latest run by creation time, then UID; null when it never ran"`
	}
}

// CronResolvedInput describes a resolved scalar input on the wire.
type CronResolvedInput cron.ResolvedInput

// TransformSchema preserves scalar types for OpenAPI consumers.
func (CronResolvedInput) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["value"] = &huma.Schema{OneOf: []*huma.Schema{{Type: huma.TypeString}, {Type: huma.TypeInteger, Format: "int64"}, {Type: huma.TypeBoolean}}}
	return schema
}

// CronJobInputsResponse resolves the current job and workflow definitions.
type CronJobInputsResponse struct {
	Body struct {
		JobUID                     string              `json:"job_uid"`
		DefinitionEventUID         string              `json:"definition_event_uid"`
		WorkflowUID                string              `json:"workflow_uid,omitempty"`
		WorkflowDefinitionEventUID string              `json:"workflow_definition_event_uid,omitempty"`
		DeclaredBy                 string              `json:"declared_by"`
		Inputs                     []CronResolvedInput `json:"inputs"`
		Errors                     []cron.InputError   `json:"errors"`
	}
}

// CronWorkflowResponse returns the workflow and events committed by its mutation.
type CronWorkflowResponse struct {
	Body struct {
		Workflow CronWorkflow `json:"workflow"`
		Events   []db.Event   `json:"events,omitempty"`
	}
}

// ListCronJobsResponse returns the selected portable jobs.
type ListCronJobsResponse struct {
	Body struct {
		Jobs         []CronJob                `json:"jobs"`
		Passovers    map[string]*CronPassover `json:"passovers"`
		LastRuns     map[string]CronRun       `json:"last_runs" doc:"Each listed job's latest run by creation time, then UID, keyed by job UID; a job that never ran has no entry"`
		ProjectPause *CronProjectPause        `json:"project_pause"`
		Controls     []string                 `json:"controls,omitempty"`
	}
}

// CronHeldWorkflowsAPIVersion is the first daemon API whose workflow list
// reports held_workflow_uids, so an exported "all" bundle can refuse omissions.
const CronHeldWorkflowsAPIVersion = "0.112.0"

// ListCronWorkflowsResponse returns the selected portable workflows.
type ListCronWorkflowsResponse struct {
	Body struct {
		Workflows []CronWorkflow `json:"workflows"`
		// HeldWorkflowUIDs names workflows the list omits because current rules
		// cannot represent them. Absent when none are held.
		HeldWorkflowUIDs []string `json:"held_workflow_uids,omitempty"`
	}
}
// CronDispatchDecision is a sanitized observation of a dispatch attempt.
type CronDispatchDecision struct {
	At                 time.Time           `json:"at"`
	DefinitionEventUID string              `json:"definition_event_uid"`
	Reason             cron.DispatchReason `json:"reason"`
	Delivered          int                 `json:"delivered"`
	More               bool                `json:"more"`
	Detail             string              `json:"detail,omitempty"`
}

// CronDispatchExplanation combines read-only eligibility with this daemon's
// retained batch observations. Eligibility does not promise a successful write.
type CronDispatchExplanation struct {
	ObservingSince *time.Time              `json:"observing_since,omitempty"`
	JobUID         string                  `json:"job_uid"`
	EvaluatedAt    time.Time               `json:"evaluated_at"`
	Gate           db.RecurringExplanation `json:"gate"`
	Last           *CronDispatchDecision   `json:"last"`
	LastNonIdle    *CronDispatchDecision   `json:"last_non_idle"`
}

// TransformSchema preserves the required null state for an absent observation.
func (CronDispatchExplanation) TransformSchema(registry huma.Registry, schema *huma.Schema) *huma.Schema {
	for _, field := range []string{"last", "last_non_idle"} {
		schema.Properties[field] = requiredNullableObjectSchema[CronDispatchDecision](registry)
	}
	return schema
}

// CronDispatchResponse contains a live explanation and optional local evidence.
type CronDispatchResponse struct{ Body CronDispatchExplanation }

// CronDispatchLogAPIMinVersion is the first daemon API that serves the
// daemon-wide dispatch log and the health cron block.
const CronDispatchLogAPIMinVersion = "0.149.0"

// CronHealth summarizes the native recurring jobs this daemon's sweeper
// evaluates, by each job's latest retained decision.
type CronHealth struct {
	ObservingSince time.Time      `json:"observing_since"`
	Jobs           int            `json:"jobs" doc:"Jobs the sweeper evaluated and still enumerates"`
	ByReason       map[string]int `json:"by_reason" doc:"Jobs counted by their latest decision reason"`
}

// CronDispatchLogEntry is one retained change in a job's dispatch decisions.
type CronDispatchLogEntry struct {
	ProjectID int64                `json:"project_id"`
	JobUID    string               `json:"job_uid"`
	Decision  CronDispatchDecision `json:"decision"`
}

// CronDispatchLogResponse lists this daemon's recent dispatch changes, oldest first.
type CronDispatchLogResponse struct {
	Body struct {
		ObservingSince time.Time              `json:"observing_since"`
		Entries        []CronDispatchLogEntry `json:"entries" doc:"Deliveries, skips, and reason changes since observing_since, oldest first; the daemon keeps the most recent 1000"`
	}
}

// PublicCronDispatchDecision copies an observation without local error details.
func PublicCronDispatchDecision(value *CronDispatchDecision) *CronDispatchDecision {
	if value == nil {
		return nil
	}
	out := *value
	out.Detail = out.Reason.PublicDetail()
	return &out
}

// CronJobDelivery is an opt-in, locally evaluated native delivery view.
type CronJobDelivery db.RecurringDelivery

// ShowCronJobRequest includes optional projections only on job reads.
type ShowCronJobRequest struct {
	CronDefinitionRequest
	Include string `query:"include"`
}
