package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/pkg/client/generated"
)

const cronParentIssueRequired = "parent_ref requires definition.issue"

// CronJobCreateInput creates one caller-identified definition.
type CronJobCreateInput struct {
	CronIdentityInput
	Name       string                      `json:"name"`
	Definition generated.CronJobDefinition `json:"definition"`
	ParentRef  string                      `json:"parent_ref,omitempty" jsonschema:"Optional in-project parent issue reference; must agree with definition.issue.parent_uid"`
}

// CronJobUpdateInput requires explicit compare-and-swap authority.
type CronJobUpdateInput struct {
	CronJobCreateInput
	ExpectedEventUID string `json:"expected_event_uid"`
}

func (h toolHandlers) cronJobs(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronListInput) (*sdkmcp.CallToolResult, generated.ListCronJobsResponse, error) {
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ListCronJobsResponse{}, err
	}
	return cronResult(h.options.Client.ListCronJobs(ctx, &generated.ListCronJobsRequestOptions{PathParams: &generated.ListCronJobsPath{ProjectID: p.ID}, Query: &generated.ListCronJobsQuery{IncludeDeleted: &in.IncludeDeleted}}))
}
func (h toolHandlers) cronJob(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, generated.ShowCronJobResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ShowCronJobResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ShowCronJobResponse{}, err
	}
	return cronResult(h.options.Client.ShowCronJob(ctx, &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: p.ID, CronUID: id}}))
}

func (h toolHandlers) cronJobDispatch(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, generated.ExplainCronJobDispatchResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ExplainCronJobDispatchResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ExplainCronJobDispatchResponse{}, err
	}
	supported, err := h.daemonSupportsAPIVersion(ctx, api.CronDispatchAPIMinVersion)
	if err != nil {
		return nil, generated.ExplainCronJobDispatchResponse{}, err
	}
	if !supported {
		return nil, generated.ExplainCronJobDispatchResponse{}, fmt.Errorf("cron dispatch explanation requires daemon API %s or newer", api.CronDispatchAPIMinVersion)
	}
	return cronResult(h.options.Client.ExplainCronJobDispatch(ctx, &generated.ExplainCronJobDispatchRequestOptions{PathParams: &generated.ExplainCronJobDispatchPath{ProjectID: p.ID, CronUID: id}}))
}
func (h toolHandlers) cronJobCreate(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobCreateInput) (*sdkmcp.CallToolResult, generated.ReplaceCronJobResponse, error) {
	return h.cronPutJob(ctx, in, nil)
}
func (h toolHandlers) cronJobUpdate(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobUpdateInput) (*sdkmcp.CallToolResult, generated.ReplaceCronJobResponse, error) {
	expected, err := cronExpected(in.ExpectedEventUID)
	if err != nil {
		return nil, generated.ReplaceCronJobResponse{}, err
	}
	return h.cronPutJob(ctx, in.CronJobCreateInput, &expected)
}
func (h toolHandlers) cronPutJob(ctx context.Context, in CronJobCreateInput, expected *string) (*sdkmcp.CallToolResult, generated.ReplaceCronJobResponse, error) {
	h = h.withLongRunningClient()
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ReplaceCronJobResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ReplaceCronJobResponse{}, err
	}
	if strings.TrimSpace(in.ParentRef) != "" {
		parent, err := h.cronParent(ctx, p, in.ParentRef)
		if err != nil {
			return nil, generated.ReplaceCronJobResponse{}, err
		}
		if in.Definition.Issue == nil {
			return nil, generated.ReplaceCronJobResponse{}, errors.New(cronParentIssueRequired)
		}
		if err := checkCronParentUID(in.Definition.Issue.ParentUID, parent); err != nil {
			return nil, generated.ReplaceCronJobResponse{}, err
		}
		in.Definition.Issue.ParentUID = &parent
	}
	raw, err := json.Marshal(in.Definition)
	if err != nil {
		return nil, generated.ReplaceCronJobResponse{}, err
	}
	if _, err = cron.ParseJob(raw); err != nil {
		return nil, generated.ReplaceCronJobResponse{}, err
	}
	return cronResult(h.options.Client.ReplaceCronJob(ctx, &generated.ReplaceCronJobRequestOptions{PathParams: &generated.ReplaceCronJobPath{ProjectID: p.ID, CronUID: id}, Body: &generated.ReplaceCronJobBody{Actor: &h.options.Actor, Name: in.Name, Definition: in.Definition, ExpectedEventUID: expected}}))
}
func (h toolHandlers) cronParent(ctx context.Context, p ProjectIdentity, raw string) (string, error) {
	parsed, err := shortid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if parsed.Project != "" && parsed.Project != p.Name {
		return "", errors.New("parent_ref must belong to the selected project")
	}
	ref := parsed.ShortID
	if parsed.ULID != "" {
		ref = parsed.ULID
	}
	shown, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: p.ID, Ref: ref}})
	if err != nil {
		return "", err
	}
	if shown.Issue.ProjectID != p.ID || (p.UID != "" && (shown.Issue.ProjectUID == nil || *shown.Issue.ProjectUID != p.UID)) {
		return "", fmt.Errorf("parent_ref resolved outside project %q", p.Name)
	}
	return shown.Issue.UID, nil
}
func (h toolHandlers) cronJobDelete(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronActionInput) (*sdkmcp.CallToolResult, generated.ArchiveCronJobResponse, error) {
	h = h.withLongRunningClient()
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.ArchiveCronJobResponse{}, err
	}
	expected, err := cronExpected(in.ExpectedEventUID)
	if err != nil {
		return nil, generated.ArchiveCronJobResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ArchiveCronJobResponse{}, err
	}
	return cronResult(h.options.Client.ArchiveCronJob(ctx, &generated.ArchiveCronJobRequestOptions{PathParams: &generated.ArchiveCronJobPath{ProjectID: p.ID, CronUID: id}, Body: &generated.ArchiveCronJobBody{Actor: &h.options.Actor, ExpectedEventUID: expected}}))
}
func (h toolHandlers) cronJobRestore(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronActionInput) (*sdkmcp.CallToolResult, generated.RestoreCronJobResponse, error) {
	h = h.withLongRunningClient()
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.RestoreCronJobResponse{}, err
	}
	expected, err := cronExpected(in.ExpectedEventUID)
	if err != nil {
		return nil, generated.RestoreCronJobResponse{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.RestoreCronJobResponse{}, err
	}
	return cronResult(h.options.Client.RestoreCronJob(ctx, &generated.RestoreCronJobRequestOptions{PathParams: &generated.RestoreCronJobPath{ProjectID: p.ID, CronUID: id}, Body: &generated.RestoreCronJobBody{Actor: &h.options.Actor, ExpectedEventUID: expected}}))
}

func (h toolHandlers) cronEnabledTarget(ctx context.Context, in CronEnabledActionInput) (int64, string, *string, error) {
	if err := h.requireCronControls(ctx); err != nil {
		return 0, "", nil, err
	}
	id, err := cronUID(in.UID)
	if err != nil {
		return 0, "", nil, err
	}
	expected, err := cronOptionalExpected(in.ExpectedEventUID)
	if err != nil {
		return 0, "", nil, err
	}
	p, err := h.createTarget(ctx, in.Project)
	return p.ID, id, expected, err
}
func (h toolHandlers) cronJobPause(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronEnabledActionInput) (*sdkmcp.CallToolResult, generated.PauseCronJobResponse, error) {
	h = h.withLongRunningClient()
	projectID, id, expected, err := h.cronEnabledTarget(ctx, in)
	if err != nil {
		return nil, generated.PauseCronJobResponse{}, err
	}
	return cronResult(h.options.Client.PauseCronJob(ctx, &generated.PauseCronJobRequestOptions{PathParams: &generated.PauseCronJobPath{ProjectID: projectID, CronUID: id}, Body: &generated.PauseCronJobBody{Actor: &h.options.Actor, ExpectedEventUID: expected}}))
}
func (h toolHandlers) cronJobResume(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronResumeActionInput) (*sdkmcp.CallToolResult, generated.ResumeCronJobResponse, error) {
	h = h.withLongRunningClient()
	projectID, id, expected, err := h.cronEnabledTarget(ctx, in.CronEnabledActionInput)
	if err != nil {
		return nil, generated.ResumeCronJobResponse{}, err
	}
	body := &generated.ResumeCronJobBody{Actor: &h.options.Actor, ExpectedEventUID: expected}
	if in.DiscardMissed {
		body.DiscardMissed = &in.DiscardMissed
		if _, err = h.cronDiscardCapabilities(ctx, projectID, false); err != nil {
			return nil, generated.ResumeCronJobResponse{}, err
		}
		// Retain one revision guard; an absent revision fails before the write.
		if expected == nil {
			shown, err := h.options.Client.ShowCronJob(ctx, &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: projectID, CronUID: id}})
			if err != nil {
				return nil, generated.ResumeCronJobResponse{}, err
			}
			guard, err := cronExpected(shown.Job.DefinitionEventUID)
			if err != nil {
				return nil, generated.ResumeCronJobResponse{}, err
			}
			body.ExpectedEventUID = &guard
		}
	}
	return cronResult(h.options.Client.ResumeCronJob(ctx, &generated.ResumeCronJobRequestOptions{PathParams: &generated.ResumeCronJobPath{ProjectID: projectID, CronUID: id}, Body: body}))
}
func cronOptionalExpected(value string) (*string, error) {
	if value == "" {
		return nil, nil
	}
	expected, err := cronExpected(value)
	if err != nil {
		return nil, err
	}
	return &expected, nil
}

// CronResumeActionInput adds explicitly requested backlog discard to resume.
type CronResumeActionInput struct {
	CronEnabledActionInput
	DiscardMissed bool `json:"discard_missed,omitempty" jsonschema:"Discard all undelivered scheduled occurrences through the resume cutoff; root support required"`
}

func (h toolHandlers) cronJobInputs(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, generated.GetCronJobInputsResponse, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, generated.GetCronJobInputsResponse{}, err
	}
	supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionJobInputs)
	if err != nil {
		return nil, generated.GetCronJobInputsResponse{}, err
	}
	if !supported {
		return nil, generated.GetCronJobInputsResponse{}, fmt.Errorf("cron job inputs requires daemon API %s or newer", cron.APIVersionJobInputs)
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.GetCronJobInputsResponse{}, err
	}
	return cronResult(h.options.Client.GetCronJobInputs(ctx, &generated.GetCronJobInputsRequestOptions{PathParams: &generated.GetCronJobInputsPath{ProjectID: p.ID, CronUID: id}}))
}

// checkCronParentUID treats JSON null and a nil optional pointer as absent.
// Raw validation fields and typed mutation fields share the same comparison.
func checkCronParentUID(existing any, parent string) error {
	if pointer, ok := existing.(*string); ok {
		if pointer == nil {
			return nil
		}
		existing = *pointer
	}
	if existing != nil && existing != parent {
		return errors.New("parent_ref disagrees with definition.issue.parent_uid")
	}
	return nil
}
