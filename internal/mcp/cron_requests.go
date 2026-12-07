package mcpserver

import (
	"context"
	"errors"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronRuntimeRequestInput retains caller identity across ambiguous retries.
type CronRuntimeRequestInput struct {
	CronIdentityInput
	RequestUID string `json:"request_uid,omitempty" jsonschema:"Request ULID to retry after an uncertain outcome; generated when omitted"`
	TTLSeconds *int64 `json:"ttl_seconds,omitempty" jsonschema:"Lifetime in seconds, 60..86400; default 600. Retain the same TTL for retry"`
}

// CronRequestListInput selects a current derived state without changing requests.
type CronRequestListInput struct {
	CronProjectInput
	State string `json:"state,omitempty" jsonschema:"Filter pending, answered or expired requests"`
}

func registerCronRequestTools(server *sdkmcp.Server, h toolHandlers) {
	addCronTool(server, "kata.cron_job_request_run", "Request cron job run", "Ask an optional runtime to run an enabled adapter execute job now. Root-only; requires an unpaused project. Omitting request_uid sends a new request each call; after an uncertain outcome, retry with the request_uid from the error and the same TTL. Admission launches nothing itself.", nonIdempotent(toolHints(false, false, false)), h.cronJobRequestRun)
	addCronTool(server, "kata.cron_run_request_cancel", "Request cron run cancellation", "Ask optional runtimes to cancel a currently running run. Root-only; allowed while cron is paused. Omitting request_uid sends a new request each call; after an uncertain outcome, retry with the request_uid from the error and the same TTL. Admission does not itself terminate anything.", nonIdempotent(toolHints(false, false, false)), h.cronRunRequestCancel)
	addCronTool(server, "kata.cron_request_list", "List cron requests", "Read locally retained advisory requests and their current answer state. State may change with run evidence; expired requests disappear after collection.", toolHints(true, false, false), h.cronRequestList)
}

// cronRuntimeRequest resolves the project, target UID, and request body shared
// by run and cancel requests.
func (h toolHandlers) cronRuntimeRequest(ctx context.Context, in CronRuntimeRequestInput) (int64, string, *generated.CronRequestBody, error) {
	if err := h.requireCronControls(ctx); err != nil {
		return 0, "", nil, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return 0, "", nil, err
	}
	target, err := cronUID(in.UID)
	if err != nil {
		return 0, "", nil, err
	}
	var id string
	if in.RequestUID == "" {
		// Generate just before sending so the hub's freshness check passes.
		id, err = uid.New()
	} else {
		id, err = cronUID(in.RequestUID)
	}
	return project.ID, target, &generated.CronRequestBody{UID: id, Actor: &h.options.Actor, TTLSeconds: in.TTLSeconds}, err
}

// cronRequestRetryError names the request UID when the outcome is unknown, so
// a retry replays the same request instead of admitting a second one.
func cronRequestRetryError(err error, body *generated.CronRequestBody) error {
	if envelope, ok := errors.AsType[generated.ErrorEnvelope](err); ok && envelope.Status < 500 {
		return err
	}
	return fmt.Errorf("%w; the hub may have accepted the request, so retry with request_uid %s and the same ttl_seconds", err, body.UID)
}
func (h toolHandlers) cronJobRequestRun(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRuntimeRequestInput) (*sdkmcp.CallToolResult, generated.RequestCronJobRunResponse, error) {
	projectID, target, body, err := h.cronRuntimeRequest(ctx, in)
	if err != nil {
		return nil, generated.RequestCronJobRunResponse{}, err
	}
	response, err := h.options.Client.RequestCronJobRun(ctx, &generated.RequestCronJobRunRequestOptions{PathParams: &generated.RequestCronJobRunPath{ProjectID: projectID, CronUID: target}, Body: body})
	if err != nil {
		return nil, generated.RequestCronJobRunResponse{}, cronRequestRetryError(err, body)
	}
	return cronResult(response, nil)
}
func (h toolHandlers) cronRunRequestCancel(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRuntimeRequestInput) (*sdkmcp.CallToolResult, generated.RequestCronRunCancelResponse, error) {
	projectID, target, body, err := h.cronRuntimeRequest(ctx, in)
	if err != nil {
		return nil, generated.RequestCronRunCancelResponse{}, err
	}
	response, err := h.options.Client.RequestCronRunCancel(ctx, &generated.RequestCronRunCancelRequestOptions{PathParams: &generated.RequestCronRunCancelPath{ProjectID: projectID, RunUID: target}, Body: body})
	if err != nil {
		return nil, generated.RequestCronRunCancelResponse{}, cronRequestRetryError(err, body)
	}
	return cronResult(response, nil)
}
func (h toolHandlers) cronRequestList(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronRequestListInput) (*sdkmcp.CallToolResult, generated.ListCronRequestsResponse, error) {
	if err := h.requireCronControls(ctx); err != nil {
		return nil, generated.ListCronRequestsResponse{}, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ListCronRequestsResponse{}, err
	}
	query := &generated.ListCronRequestsQuery{}
	if in.State != "" {
		query.State = new(generated.ListCronRequestsQueryState(in.State))
	}
	return cronResult(h.options.Client.ListCronRequests(ctx, &generated.ListCronRequestsRequestOptions{PathParams: &generated.ListCronRequestsPath{ProjectID: project.ID}, Query: query}))
}
