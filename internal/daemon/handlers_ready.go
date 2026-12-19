package daemon

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func registerReadyHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "claimNextReadyIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/ready/actions/claim",
	}, claimNextReadyIssueHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "readyIssues",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/ready",
	}, func(ctx context.Context, in *api.ReadyRequest) (*api.ReadyResponse, error) {
		// Validate mutual exclusion
		if in.Unowned && in.Owner != "" {
			return nil, api.NewError(400, "validation",
				"--unowned and --owner are mutually exclusive", "", nil)
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		filter := db.ReadyIssuesFilter{
			PriorityFirst:   in.Sort == "priority",
			Unowned:         in.Unowned,
			Owner:           in.Owner,
			Labels:          in.Labels,
			ExcludeLabels:   in.ExcludeLabels,
			DefaultTimezone: cfg.defaultTimezone(),
			IssueScope:      issueScopeFromContext(ctx),
		}
		issues, err := cfg.DB.ReadyIssues(ctx, in.ProjectID, in.Limit, filter)
		if err != nil {
			return nil, internalAPIError(err)
		}
		issueOuts, err := hydrateIssueOuts(ctx, cfg.DB, cfg.defaultTimezone(), in.ProjectID, issues)
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := &api.ReadyResponse{}
		addIssueWebURLs(cfg, issueOuts)
		out.Body.Issues = issueOuts
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "readyIssuesGlobal",
		Method:      "GET",
		Path:        "/api/v1/ready",
	}, func(ctx context.Context, in *api.ReadyGlobalRequest) (*api.ReadyGlobalResponse, error) {
		// Validate mutual exclusion (mirrors the per-project endpoint)
		if in.Unowned && in.Owner != "" {
			return nil, api.NewError(400, "validation",
				"--unowned and --owner are mutually exclusive", "", nil)
		}
		filter := db.ReadyIssuesFilter{
			PriorityFirst:   in.Sort == "priority",
			Unowned:         in.Unowned,
			Owner:           in.Owner,
			Labels:          in.Labels,
			ExcludeLabels:   in.ExcludeLabels,
			DefaultTimezone: cfg.defaultTimezone(),
			IssueScope:      issueScopeFromContext(ctx),
		}
		issues, err := cfg.DB.ReadyIssuesGlobal(ctx, in.Limit, filter)
		if err != nil {
			return nil, internalAPIError(err)
		}
		bare := make([]db.Issue, len(issues))
		for i, iss := range issues {
			bare[i] = iss.Issue
		}
		issueOuts, err := hydrateIssueOutsCrossProject(ctx, cfg.DB, cfg.defaultTimezone(), bare)
		if err != nil {
			return nil, internalAPIError(err)
		}
		rows := make([]api.ReadyGlobalIssueOut, len(issueOuts))
		for i, io := range issueOuts {
			io.WebURL = issueWebURL(cfg, io.UID)
			rows[i] = api.ReadyGlobalIssueOut{IssueOut: io, ProjectName: issues[i].ProjectName}
		}
		out := &api.ReadyGlobalResponse{}
		out.Body.Issues = rows
		return out, nil
	})
}
