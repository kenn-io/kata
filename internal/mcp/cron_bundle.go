package mcpserver

import (
	"context"
	"encoding/json/jsontext"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronExportInput selects cron definitions to export from a project.
type CronExportInput struct {
	CronProjectInput
	JobUIDs      []string `json:"job_uids,omitempty"`
	WorkflowUIDs []string `json:"workflow_uids,omitempty"`
	All          bool     `json:"all,omitempty"`
}

// CronImportInput configures independent copies of a cron bundle in a project.
type CronImportInput struct {
	CronProjectInput
	Bundle        jsontext.Value    `json:"bundle"`
	IssueMappings map[string]string `json:"issue_mappings,omitempty" jsonschema:"Source issue UID to destination in-project issue reference"`
	KeepEnabled   bool              `json:"keep_enabled,omitempty"`
	Replace       bool              `json:"replace,omitempty"`
	DryRun        bool              `json:"dry_run,omitempty"`
}

func (h toolHandlers) cronBundleProject(ctx context.Context, selector string) (cron.BundleProject, error) {
	p, err := h.createTarget(ctx, selector)
	if err != nil {
		return cron.BundleProject{}, err
	}
	if p.UID == "" {
		shown, err := h.options.Client.ShowProject(ctx, &generated.ShowProjectRequestOptions{PathParams: &generated.ShowProjectPath{ProjectID: p.ID}})
		if err != nil {
			return cron.BundleProject{}, err
		}
		p.UID = shown.Project.UID
	}
	return cron.BundleProject{ID: p.ID, UID: p.UID, Name: p.Name}, nil
}

func (h toolHandlers) cronExport(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronExportInput) (*sdkmcp.CallToolResult, cron.Bundle, error) {
	selection := cron.BundleSelection{Jobs: in.JobUIDs, Workflows: in.WorkflowUIDs, All: in.All}
	if err := selection.Normalize(); err != nil {
		return nil, cron.Bundle{}, err
	}
	p, err := h.cronBundleProject(ctx, in.Project)
	if err != nil {
		return nil, cron.Bundle{}, err
	}
	if selection.All {
		// Older daemons cannot say which workflows their list omits.
		if err := h.requireDaemonAPI(ctx, api.CronHeldWorkflowsAPIVersion, "cron export all"); err != nil {
			return nil, cron.Bundle{}, err
		}
	}
	bundle, err := cron.ExportBundle(ctx, cron.NewBundleDaemon(h.options.Client.Client), p, selection)
	return successResult(), bundle, err
}

func (h toolHandlers) cronImport(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronImportInput) (*sdkmcp.CallToolResult, cron.BundleImportReport, error) {
	bundle, err := cron.ParseBundle(in.Bundle)
	if err != nil {
		return nil, cron.BundleImportReport{}, err
	}
	p, err := h.cronBundleProject(ctx, in.Project)
	if err != nil {
		return nil, cron.BundleImportReport{}, err
	}
	pairs := make([][2]string, 0, len(in.IssueMappings))
	for raw, ref := range in.IssueMappings {
		pairs = append(pairs, [2]string{raw, ref})
	}
	refs, err := cron.NormalizeBundleIssueMappings(pairs)
	if err != nil {
		return nil, cron.BundleImportReport{}, err
	}
	mappings := make(map[string]string, len(refs))
	for source, ref := range refs {
		target, err := h.cronIssueRef(ctx, ProjectIdentity{ID: p.ID, UID: p.UID, Name: p.Name}, "issue_mappings", ref)
		if err != nil {
			return nil, cron.BundleImportReport{}, err
		}
		mappings[source] = target
	}
	plan, err := cron.PlanBundle(bundle, cron.BundleTarget{ProjectUID: p.UID, IssueMappings: mappings, KeepEnabled: in.KeepEnabled})
	if err != nil {
		return nil, cron.BundleImportReport{}, err
	}
	if !in.DryRun {
		h = h.withLongRunningClient()
	}
	report, err := cron.ImportBundle(
		ctx,
		cron.NewBundleDaemon(h.options.Client.Client),
		p,
		plan,
		cron.BundleImportOptions{Replace: in.Replace, DryRun: in.DryRun, Actor: h.options.Actor},
	)
	// A stopped import keeps completed and uncertain items visible to the caller.
	return &sdkmcp.CallToolResult{IsError: err != nil}, report, nil
}
