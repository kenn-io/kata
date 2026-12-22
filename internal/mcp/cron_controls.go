package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronProjectPauseInput supplies a reason while retaining the configured actor.
type CronProjectPauseInput struct {
	CronProjectInput
	Reason string `json:"reason,omitempty" jsonschema:"Pause reason, up to 256 bytes"`
}

func registerCronProjectControlTools(server *sdkmcp.Server, h toolHandlers) {
	addCronTool(server, "kata.cron_project_pause", "Pause project cron", "Stop native cron delivery and ask adapters to launch no new work. Root-only; running work may finish. Repeating retains the original pause reason and timestamp.", toolHints(false, false, false), h.cronProjectPause)
	addCronTool(server, "kata.cron_project_resume", "Resume project cron", "Resume project cron policy at its owning hub. Preserves per-job flags; missed native children follow each job's catch-up policy.", toolHints(false, true, false), h.cronProjectResume)
}

// requireCronControls refuses before a route an older daemon does not have.
func (h toolHandlers) requireCronControls(ctx context.Context) error {
	supported, err := h.daemonSupportsAPIVersion(ctx, cron.APIVersionControls)
	if err != nil {
		return err
	}
	if !supported {
		return fmt.Errorf("cron pause, discard, and runtime requests require daemon API %s or newer", cron.APIVersionControls)
	}
	return nil
}

func (h toolHandlers) cronProjectPause(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronProjectPauseInput) (*sdkmcp.CallToolResult, generated.PauseCronProjectResponse, error) {
	if err := h.requireCronControls(ctx); err != nil {
		return nil, generated.PauseCronProjectResponse{}, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.PauseCronProjectResponse{}, err
	}
	return cronResult(h.options.Client.PauseCronProject(ctx, &generated.PauseCronProjectRequestOptions{PathParams: &generated.PauseCronProjectPath{ProjectID: project.ID}, Body: &generated.PauseCronProjectBody{Actor: &h.options.Actor, Reason: &in.Reason}}))
}
func (h toolHandlers) cronProjectResume(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronProjectResumeInput) (*sdkmcp.CallToolResult, generated.ResumeCronProjectResponse, error) {
	if err := h.requireCronControls(ctx); err != nil {
		return nil, generated.ResumeCronProjectResponse{}, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ResumeCronProjectResponse{}, err
	}
	options := &generated.ResumeCronProjectRequestOptions{PathParams: &generated.ResumeCronProjectPath{ProjectID: project.ID}, Body: &generated.ResumeCronProjectBody{Actor: &h.options.Actor}}
	if in.DiscardMissed {
		revision, capErr := h.cronDiscardCapabilities(ctx, project.ID, true)
		if capErr != nil {
			return nil, generated.ResumeCronProjectResponse{}, capErr
		}
		options.Query = &generated.ResumeCronProjectQuery{DiscardMissed: &in.DiscardMissed}
		options.Header = &generated.ResumeCronProjectHeaders{IfMatch: new(recurrenceclient.ETag(revision))}
	}
	return cronResult(h.options.Client.ResumeCronProject(ctx, options))
}

// CronProjectResumeInput optionally discards scheduled project backlog.
type CronProjectResumeInput struct {
	CronProjectInput
	DiscardMissed bool `json:"discard_missed,omitempty" jsonschema:"Discard all undelivered scheduled occurrences through the resume cutoff; root support required"`
}

func (h toolHandlers) cronDiscardCapabilities(ctx context.Context, pid int64, project bool) (int64, error) {
	caps, err := h.options.Client.GetCronCapabilities(ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: pid}})
	if err != nil {
		return 0, err
	}
	if caps == nil || !slices.Contains(caps.Controls, "resume_discard_missed") || (project && caps.ProjectRevision <= 0) {
		return 0, errors.New("this daemon cannot discard missed runs for the project; run it against the project's owning hub, or upgrade the daemon")
	}
	return caps.ProjectRevision, nil
}
