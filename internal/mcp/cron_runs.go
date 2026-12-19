package mcpserver

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/timeparse"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronUsageAPIFloor is the first daemon API with live run usage.
const CronUsageAPIFloor = "0.100.0"

const cronUsageTimeout = 15 * time.Second

// CronRunStatsInput selects a bounded execution-time window.
type CronRunStatsInput struct {
	CronProjectInput
	JobUID      string `json:"job_uid,omitempty"`
	WorkflowUID string `json:"workflow_uid,omitempty"`
	Since       string `json:"since,omitempty"`
	Until       string `json:"until,omitempty"`
	Bucket      string `json:"bucket,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
}

// CronRunObserveInput reports evidence, without process execution authority.
type CronRunObserveInput struct {
	CronIdentityInput
	ExpectedRevision           int64                              `json:"expected_revision" jsonschema:"Current run revision; 0 for a new caller-retained UID; identical retries are replayed"`
	Teammate                   *string                            `json:"teammate,omitempty" jsonschema:"Per-call teammate; empty suppresses the startup default without changing accountable actor"`
	JobUID                     *string                            `json:"job_uid,omitempty"`
	DefinitionEventUID         *string                            `json:"definition_event_uid,omitempty"`
	WorkflowUID                *string                            `json:"workflow_uid,omitempty"`
	WorkflowDefinitionEventUID *string                            `json:"workflow_definition_event_uid,omitempty"`
	IssueUID                   *string                            `json:"issue_uid,omitempty"`
	OccurrenceKey              *string                            `json:"occurrence_key,omitempty"`
	ExecutorLabel              *string                            `json:"executor_label,omitempty"`
	Status                     generated.ObserveCronRunBodyStatus `json:"status"`
	Summary                    cron.Summary                       `json:"summary"`
	StartedAt                  *time.Time                         `json:"started_at,omitempty"`
	EndedAt                    *time.Time                         `json:"ended_at,omitempty"`
}

// restrictCronSessionSchema narrows the inferred nullable session fields to the
// contract cron.ParseSummary enforces: 1-64 sessions, a non-empty step, and a
// true-only incomplete marker, none of them null.
func restrictCronSessionSchema(schema *jsonschema.Schema) {
	if schema == nil {
		panic("cron run observe schema is nil")
	}
	summarySchema := schema.Properties["summary"]
	if summarySchema == nil {
		panic("cron run observe schema missing summary")
	}
	summary := summarySchema.Properties
	sessions, incomplete := summary["sessions"], summary["sessions_incomplete"]
	if sessions == nil || sessions.Items == nil || incomplete == nil {
		panic("cron run observe schema missing session fields")
	}
	step := sessions.Items.Properties["step"]
	if step == nil {
		panic("cron run observe schema missing session step")
	}
	one, most, maxStep, marker := 1, 64, 256, any(true)
	sessions.Type, sessions.Types, sessions.MinItems, sessions.MaxItems = "array", nil, &one, &most
	step.Type, step.Types, step.MinLength, step.MaxLength = "string", nil, &one, &maxStep
	incomplete.Type, incomplete.Types, incomplete.Const = "boolean", nil, &marker
}

// UnmarshalJSON validates the original summary before generated optional fields can erase
// explicit null members during decoding and re-encoding. The daemon applies the
// summary size limit to canonical bytes, so escaped text is not measured here.
func (in *CronRunObserveInput) UnmarshalJSON(raw []byte) error {
	var document struct {
		Summary jsontext.Value `json:"summary"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return err
	}
	var summary cron.Summary
	if err := summary.UnmarshalJSON(document.Summary); err != nil {
		return err
	}
	type plain CronRunObserveInput
	return json.Unmarshal(raw, (*plain)(in))
}
func registerCronRunTools(server *sdkmcp.Server, h toolHandlers) {
	read := toolHints(true, false, false)
	addCronTool(server, "kata.cron_run_stats", "Summarize cron runs", "Read bounded statistics for retained runs in a time window.", read, h.cronRunStats)
	addCronTool(server, "kata.cron_runs", "List cron run evidence", "Read bounded run observations, filtered by job, status, reason, issue, executor label, teammate or recording time, with next_before_uid pagination. Omit project to read across the startup scope. Evidence does not prove or launch execution.", read, h.cronRuns)
	if h.options.CronUsage {
		registerCronUsageTool(server, h)
	}
	addCronTool(server, "kata.cron_run", "Read cron run evidence", "Read one independently attributed run observation; never launches work or claims issue ownership.", read, h.cronRun)
	addCronTool(server, "kata.cron_run_observe", "Record cron run evidence", "Record evidence using a retained run UID and expected_revision (0 for new). Status skipped records that a decided occurrence was not run: it needs no issue_uid or started_at and requires ended_at; put the reason in summary.message as a first line reason: <code>. Each observation replaces the previous summary, and omitting sessions clears them. Identical retries are replayed. Does not launch work, claim ownership, or change linked issue status.", toolHints(false, true, false), h.cronRunObserve)
}

func registerCronUsageTool(server *sdkmcp.Server, h toolHandlers) {
	addCronTool(server, "kata.cron_run_usage", "Read cron run usage", "Read the live AgentsView cost of a recorded cron run and each session it used.", toolHints(true, false, true), h.cronRunUsage)
}

// CronRunStatsOutput preserves nullable numbers from the daemon response.
type CronRunStatsOutput struct {
	generated.GetCronRunStatsResponse
	Buckets *[]generated.RunStatBucket `json:"buckets,omitzero"`
}

func (h toolHandlers) cronRunStats(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRunStatsInput) (*sdkmcp.CallToolResult, CronRunStatsOutput, error) {
	var err error
	for _, id := range []*string{&in.JobUID, &in.WorkflowUID} {
		if *id != "" {
			*id, err = cronUID(*id)
			if err != nil {
				return nil, CronRunStatsOutput{}, err
			}
		}
	}
	in.Since, in.Until, err = timeparse.Window(in.Since, in.Until, time.Now())
	if err != nil {
		return nil, CronRunStatsOutput{}, err
	}
	supported, err := h.daemonSupportsAPIVersion(ctx, api.CronRunStatsAPIVersion)
	if err != nil {
		return nil, CronRunStatsOutput{}, err
	}
	if !supported {
		return nil, CronRunStatsOutput{}, errors.New("cron run stats requires daemon API " + api.CronRunStatsAPIVersion + " or newer; upgrade the daemon")
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, CronRunStatsOutput{}, err
	}
	response, err := h.options.Client.GetCronRunStats(ctx, &generated.GetCronRunStatsRequestOptions{PathParams: &generated.GetCronRunStatsPath{ProjectID: p.ID}, Query: &generated.GetCronRunStatsQuery{JobUID: optionalString(in.JobUID), WorkflowUID: optionalString(in.WorkflowUID), Since: optionalString(in.Since), Until: optionalString(in.Until), Bucket: optionalString(in.Bucket), Timezone: optionalString(in.Timezone)}})
	if err != nil {
		return nil, CronRunStatsOutput{}, err
	}
	return successResult(), CronRunStatsOutput{GetCronRunStatsResponse: *response, Buckets: response.Buckets}, nil
}
func (h toolHandlers) cronRun(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, generated.ShowCronRunResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ShowCronRunResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ShowCronRunResponse{}, err
	}
	return cronResult(h.options.Client.ShowCronRun(ctx, &generated.ShowCronRunRequestOptions{PathParams: &generated.ShowCronRunPath{ProjectID: p.ID, RunUID: id}}))
}
func (h toolHandlers) cronRunObserve(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRunObserveInput) (*sdkmcp.CallToolResult, generated.ObserveCronRunResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	handle, err := teammate.Resolve(in.Teammate, h.options.Teammate)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	raw, err := json.Marshal(in.Summary)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	summaryDoc, err := cron.ParseSummary(raw)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	if summaryDoc.HasSessions() {
		supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionRunSessions)
		if err != nil {
			return nil, generated.ObserveCronRunResponse{}, err
		}
		if !supported {
			return nil, generated.ObserveCronRunResponse{}, fmt.Errorf("cron run sessions require daemon API %s or newer; upgrade the daemon", cron.APIVersionRunSessions)
		}
	}
	if summaryDoc.UsesV2() {
		supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionRunSummaryV2)
		if err != nil {
			return nil, generated.ObserveCronRunResponse{}, err
		}
		if !supported {
			return nil, generated.ObserveCronRunResponse{}, fmt.Errorf("structured cron run summaries require daemon API %s or newer; upgrade the daemon", cron.APIVersionRunSummaryV2)
		}
	}
	var summary generated.Summary
	if err := json.Unmarshal(raw, &summary); err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	return cronResult(h.options.Client.ObserveCronRun(ctx, &generated.ObserveCronRunRequestOptions{PathParams: &generated.ObserveCronRunPath{ProjectID: p.ID, RunUID: id}, Body: &generated.ObserveCronRunBody{Actor: &h.options.Actor, ExpectedRevision: in.ExpectedRevision, Teammate: optionalString(handle), JobUID: in.JobUID, DefinitionEventUID: in.DefinitionEventUID, WorkflowUID: in.WorkflowUID, WorkflowDefinitionEventUID: in.WorkflowDefinitionEventUID, IssueUID: in.IssueUID, OccurrenceKey: in.OccurrenceKey, ExecutorLabel: in.ExecutorLabel, Status: in.Status, Summary: summary, StartedAt: in.StartedAt, EndedAt: in.EndedAt}}))
}

func (h toolHandlers) cronRunUsage(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, generated.GetCronRunUsageResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.GetCronRunUsageResponse{}, err
	}
	if err := h.requireDaemonAPI(ctx, CronUsageAPIFloor, "cron run usage"); err != nil {
		return nil, generated.GetCronRunUsageResponse{}, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.GetCronRunUsageResponse{}, err
	}
	h = h.withLongRunningClient()
	ctx, cancel := context.WithTimeout(ctx, cronUsageTimeout)
	defer cancel()
	response, err := h.options.Client.GetCronRunUsageWithResponse(ctx, &generated.GetCronRunUsageRequestOptions{PathParams: &generated.GetCronRunUsagePath{ProjectID: project.ID, RunUID: id}})
	if err != nil {
		return nil, generated.GetCronRunUsageResponse{}, err
	}
	var object map[string]jsontext.Value
	if response == nil || json.Unmarshal(response.Body, &object) != nil || object == nil {
		return nil, generated.GetCronRunUsageResponse{}, errors.New("invalid cron usage response: expected an object")
	}
	// Validate a projection of known fields so unknown numeric values remain
	// opaque, even when they exceed the range of the schema validator's floats.
	schema := cronOutputSchema[generated.GetCronRunUsageResponse]("kata.cron_run_usage")
	sessionsSchema := schema.Properties["sessions"]
	if sessionsSchema == nil || sessionsSchema.Items == nil {
		return nil, generated.GetCronRunUsageResponse{}, errors.New("invalid cron usage schema: missing sessions items")
	}
	for key := range object {
		if schema.Properties[key] == nil {
			delete(object, key)
		}
	}
	if rawSessions, ok := object["sessions"]; ok {
		var sessions []map[string]jsontext.Value
		if json.Unmarshal(rawSessions, &sessions) == nil && sessions != nil {
			for _, session := range sessions {
				for key := range session {
					if sessionsSchema.Items.Properties[key] == nil {
						delete(session, key)
					}
				}
			}
			object["sessions"], err = json.Marshal(sessions)
			if err != nil {
				return nil, generated.GetCronRunUsageResponse{}, fmt.Errorf("invalid cron usage response: %w", err)
			}
		}
	}
	projection, err := json.Marshal(object)
	if err != nil {
		return nil, generated.GetCronRunUsageResponse{}, fmt.Errorf("invalid cron usage response: %w", err)
	}
	var value any
	if err := json.Unmarshal(projection, &value); err != nil {
		return nil, generated.GetCronRunUsageResponse{}, fmt.Errorf("invalid cron usage response: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, generated.GetCronRunUsageResponse{}, fmt.Errorf("invalid cron usage schema: %w", err)
	}
	if err := resolved.Validate(value); err != nil {
		return nil, generated.GetCronRunUsageResponse{}, fmt.Errorf("invalid cron usage response: %w", err)
	}
	return &sdkmcp.CallToolResult{StructuredContent: jsontext.Value(response.Body), Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(response.Body)}}}, *response.JSON200, nil
}
