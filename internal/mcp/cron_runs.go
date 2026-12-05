package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronRunsInput requests a bounded project history page.
type CronRunsInput struct {
	CronProjectInput
	Limit     *int64   `json:"limit,omitempty" jsonschema:"Results from 1 through 100; omit for 20"`
	BeforeUID string   `json:"before_uid,omitempty" jsonschema:"next_before_uid from the preceding page"`
	JobUID    string   `json:"job_uid,omitempty"`
	Status    []string `json:"status,omitempty" jsonschema:"List only runs with any of these statuses: running, succeeded, failed, cancelled, unknown or skipped; omit for all"`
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
	Summary                    generated.Summary                  `json:"summary"`
	StartedAt                  *time.Time                         `json:"started_at,omitempty"`
	EndedAt                    *time.Time                         `json:"ended_at,omitempty"`
}

func registerCronRunTools(server *sdkmcp.Server, h toolHandlers) {
	read := toolHints(true, false, false)
	addCronTool(server, "kata.cron_runs", "List cron run evidence", "Read bounded run observations with job and status filtering and next_before_uid pagination. Evidence does not prove or launch execution.", read, h.cronRuns)
	addCronTool(server, "kata.cron_run", "Read cron run evidence", "Read one independently attributed run observation; never launches work or claims issue ownership.", read, h.cronRun)
	addCronTool(server, "kata.cron_run_observe", "Record cron run evidence", "Record evidence using a retained run UID and expected_revision (0 for new). Status skipped records that a decided occurrence was not run: it needs no issue_uid or started_at and requires ended_at; put the reason in summary.message as a first line reason: <code>. Identical retries are replayed. Does not launch work, claim ownership, or change linked issue status.", toolHints(false, true, false), h.cronRunObserve)
}
func (h toolHandlers) cronRuns(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRunsInput) (*sdkmcp.CallToolResult, generated.ListCronRunsResponse, error) {
	limit := int64(defaultResultLimit)
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > maximumResultLimit {
		return nil, generated.ListCronRunsResponse{}, errors.New("limit must be from 1 through 100")
	}
	var err error
	if in.BeforeUID != "" {
		in.BeforeUID, err = cronUID(in.BeforeUID)
		if err != nil {
			return nil, generated.ListCronRunsResponse{}, err
		}
	}
	if in.JobUID != "" {
		in.JobUID, err = cronUID(in.JobUID)
		if err != nil {
			return nil, generated.ListCronRunsResponse{}, err
		}
	}
	var status []generated.ListCronRunsQueryStatus
	for _, raw := range compactStrings(in.Status) {
		value := generated.ListCronRunsQueryStatus(raw)
		if value.Validate() != nil {
			return nil, generated.ListCronRunsResponse{}, errors.New("status must be any of running, succeeded, failed, cancelled, unknown, skipped")
		}
		status = append(status, value)
	}
	if len(status) > 0 {
		supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionRunStatusFilter)
		if err != nil {
			return nil, generated.ListCronRunsResponse{}, err
		}
		if !supported {
			return nil, generated.ListCronRunsResponse{}, fmt.Errorf("cron run status filter requires daemon API %s or newer", cron.APIVersionRunStatusFilter)
		}
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ListCronRunsResponse{}, err
	}
	return cronResult(h.options.Client.ListCronRuns(ctx, &generated.ListCronRunsRequestOptions{PathParams: &generated.ListCronRunsPath{ProjectID: p.ID}, Query: &generated.ListCronRunsQuery{Limit: &limit, JobUID: optionalString(in.JobUID), BeforeUID: optionalString(in.BeforeUID), Status: status}}))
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
	if _, err = cron.ParseSummary(raw); err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ObserveCronRunResponse{}, err
	}
	return cronResult(h.options.Client.ObserveCronRun(ctx, &generated.ObserveCronRunRequestOptions{PathParams: &generated.ObserveCronRunPath{ProjectID: p.ID, RunUID: id}, Body: &generated.ObserveCronRunBody{Actor: &h.options.Actor, ExpectedRevision: in.ExpectedRevision, Teammate: optionalString(handle), JobUID: in.JobUID, DefinitionEventUID: in.DefinitionEventUID, WorkflowUID: in.WorkflowUID, WorkflowDefinitionEventUID: in.WorkflowDefinitionEventUID, IssueUID: in.IssueUID, OccurrenceKey: in.OccurrenceKey, ExecutorLabel: in.ExecutorLabel, Status: in.Status, Summary: in.Summary, StartedAt: in.StartedAt, EndedAt: in.EndedAt}}))
}
