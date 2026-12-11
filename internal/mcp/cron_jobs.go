package mcpserver

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/cronhistory"
	"go.kenn.io/kata/internal/db"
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

// CronJobHistoryInput selects one page of retained job definitions.
type CronJobHistoryInput struct {
	CronIdentityInput
	Diff           bool   `json:"diff,omitempty" jsonschema:"Include exact field changes against the preceding retained version"`
	Limit          *int64 `json:"limit,omitempty" jsonschema:"Results from 1 through 100; omit for 20"`
	BeforeEventUID string `json:"before_event_uid,omitempty" jsonschema:"next_before_event_uid from the preceding page"`
}

type cronJobHistoryFields generated.CronDefinitionVersion

// cronJobHistoryDefinition keeps a top-level JSON null distinct from an empty
// object. The generated client uses map[string]any, while encoding/json/v2
// encodes a nil map as {} by default.
type cronJobHistoryDefinition map[string]any

func (d cronJobHistoryDefinition) MarshalJSON() ([]byte, error) {
	if d == nil {
		return []byte("null"), nil
	}
	return json.Marshal(map[string]any(d))
}

// CronJobHistoryVersion is a retained job definition and its optional changes.
type CronJobHistoryVersion struct {
	cronJobHistoryFields
	Definition cronJobHistoryDefinition `json:"definition"`
	Changes    jsontext.Value           `json:"changes,omitzero"`
}

// CronJobHistoryOutput contains a page of job definition history.
type CronJobHistoryOutput struct {
	Versions           []CronJobHistoryVersion `json:"versions"`
	NextBeforeEventUID *string                 `json:"next_before_event_uid,omitempty"`
	SkippedEventUIDs   []string                `json:"skipped_event_uids,omitempty"`
}

func (h toolHandlers) cronJobHistory(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobHistoryInput) (*sdkmcp.CallToolResult, CronJobHistoryOutput, error) {
	var out CronJobHistoryOutput
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, out, err
	}
	in.BeforeEventUID = strings.ToUpper(strings.TrimSpace(in.BeforeEventUID))
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, out, err
	}
	fetch := func(ctx context.Context, limit *int64, cursor string) (*generated.ListCronVersionsResponseBody, error) {
		return h.options.Client.ListCronJobVersions(ctx, &generated.ListCronJobVersionsRequestOptions{PathParams: &generated.ListCronJobVersionsPath{ProjectID: project.ID, CronUID: id}, Query: &generated.ListCronJobVersionsQuery{Limit: limit, BeforeEventUID: optionalString(cursor)}})
	}
	response, err := fetch(ctx, in.Limit, in.BeforeEventUID)
	if err != nil {
		return nil, out, err
	}
	out.NextBeforeEventUID, out.SkippedEventUIDs = response.NextBeforeEventUID, response.SkippedEventUids
	out.Versions = make([]CronJobHistoryVersion, len(response.Versions))
	for i, v := range response.Versions {
		fields := cronJobHistoryFields(v)
		if fields.Actor != nil {
			display := authorname.Display(*fields.Actor)
			fields.Actor = &display
		}
		out.Versions[i].cronJobHistoryFields = fields
		out.Versions[i].Definition = cronJobHistoryDefinition(v.Definition)
	}
	if in.Diff {
		page, err := cronHistoryPage(response)
		if err != nil {
			return nil, out, err
		}
		enriched, err := cronhistory.Diff(ctx, page, true, func(ctx context.Context, cursor string) (db.CronVersionPage, error) {
			older, err := fetch(ctx, new(int64(1)), cursor)
			if err != nil {
				return db.CronVersionPage{}, err
			}
			return cronHistoryPage(older)
		})
		if err != nil {
			return nil, out, err
		}
		for i := range out.Versions {
			out.Versions[i].Changes = enriched.Versions[i].Changes
		}
		out.SkippedEventUIDs = enriched.SkippedEventUIDs
	}
	return successResult(), out, nil
}

// Convert only typed values needed by the shared differ. Marshal the opaque
// document once, preserving the generated decoder's json.Number tokens.
func cronHistoryPage(in *generated.ListCronVersionsResponseBody) (db.CronVersionPage, error) {
	out := db.CronVersionPage{SkippedEventUIDs: in.SkippedEventUids, Versions: make([]db.CronDefinitionVersion, 0, len(in.Versions))}
	if in.NextBeforeEventUID != nil {
		out.NextBeforeEventUID = *in.NextBeforeEventUID
	}
	for _, v := range in.Versions {
		var definition jsontext.Value
		if v.Definition == nil {
			definition = jsontext.Value(`null`)
		} else {
			var err error
			definition, err = json.Marshal(v.Definition)
			if err != nil {
				return db.CronVersionPage{}, err
			}
		}
		out.Versions = append(out.Versions, db.CronDefinitionVersion{Name: v.Name, Definition: definition, DeletedAt: v.DeletedAt})
	}
	return out, nil
}

// Optional fields are absent when the daemon predates job last-run reads.
type cronJobOutput struct {
	generated.ShowCronJobResponse
	LastRun **generated.ShowCronJobResponseBody_LastRun `json:"last_run,omitzero"`
}

func (h toolHandlers) cronJob(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronIdentityInput) (*sdkmcp.CallToolResult, cronJobOutput, error) {
	id, err := cronUID(in.UID)
	if err != nil {
		return nil, cronJobOutput{}, err
	}
	p, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, cronJobOutput{}, err
	}
	supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionJobLastRun)
	if err != nil {
		return nil, cronJobOutput{}, err
	}
	result, response, err := cronResult(h.options.Client.ShowCronJob(ctx, &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: p.ID, CronUID: id}, Query: &generated.ShowCronJobQuery{Include: new("delivery")}}))
	out := cronJobOutput{ShowCronJobResponse: response}
	if supported {
		out.LastRun = &response.LastRun
	}
	return result, out, err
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
		parent, err := h.cronIssueRef(ctx, p, "parent_ref", in.ParentRef)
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
func (h toolHandlers) cronIssueRef(ctx context.Context, p ProjectIdentity, field, raw string) (string, error) {
	parsed, err := shortid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if parsed.Project != "" && parsed.Project != p.Name {
		return "", fmt.Errorf("%s must belong to the selected project", field)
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
		return "", fmt.Errorf("%s resolved outside project %q", field, p.Name)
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
