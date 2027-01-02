package issueapi

import (
	"context"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func registerDigestHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "digestGlobal",
		Method:      "GET",
		Path:        "/api/v1/digest",
	}, func(ctx context.Context, in *api.DigestRequest) (*api.DigestResponse, error) {
		return doDigest(ctx, cfg, 0, in.Since, in.Until, in.Actors)
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "digestProject",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/digest",
	}, func(ctx context.Context, in *api.DigestProjectRequest) (*api.DigestResponse, error) {
		if in.ProjectID <= 0 {
			return nil, api.NewError(400, "validation",
				"project_id must be a positive integer", "", nil)
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		return doDigest(ctx, cfg, in.ProjectID, in.Since, in.Until, in.Actors)
	})
}

// doDigest is the shared implementation for both digest endpoints.
func doDigest(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
	sinceStr, untilStr string,
	actors []string,
) (*api.DigestResponse, error) {
	since, err := time.Parse(time.RFC3339, sinceStr)
	if err != nil {
		return nil, api.NewError(400, "validation",
			"since must be an RFC3339 timestamp", "", nil)
	}
	var until time.Time
	if untilStr == "" {
		until = time.Now().UTC()
	} else {
		until, err = time.Parse(time.RFC3339, untilStr)
		if err != nil {
			return nil, api.NewError(400, "validation",
				"until must be an RFC3339 timestamp", "", nil)
		}
	}
	if !until.After(since) {
		return nil, api.NewError(400, "validation",
			"until must be strictly after since", "", nil)
	}

	window := db.EventsInWindowParams{
		Since:     since.UTC().Format("2006-01-02T15:04:05.000Z"),
		Until:     until.UTC().Format("2006-01-02T15:04:05.000Z"),
		ProjectID: projectID,
		Actors:    actors,
	}

	var result db.DigestResult
	if httpd.IssueScopeFromContext(ctx) == nil {
		result, err = cfg.DB.DigestInWindow(ctx, window)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
	} else {
		rows, err := cfg.DB.EventsInWindow(ctx, window)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		rows, _, err = httpd.FilterIssueScopedReportEvents(ctx, cfg.DB, rows, false)
		if err != nil {
			return nil, err
		}
		// Events keep the project name from when they were written.
		projects, err := cfg.DB.ListProjectsIncludingArchived(ctx)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		names := make(map[int64]string, len(projects))
		for _, project := range projects {
			names[project.ID] = project.Name
		}
		builder := db.NewDigestBuilder()
		for _, row := range rows {
			if name, ok := names[row.ProjectID]; ok {
				row.ProjectName = name
			}
			builder.AddEvent(row)
		}
		result = builder.Build()
	}

	out := &api.DigestResponse{}
	out.Body.Since = since.UTC()
	out.Body.Until = until.UTC()
	out.Body.ProjectID = projectID
	out.Body.EventCount = result.EventCount
	out.Body.Totals = toAPIDigestTotals(result.Totals)
	out.Body.Actors = toAPIDigestActors(result.Actors)
	return out, nil
}

func toAPIDigestTotals(t db.DigestTotals) api.DigestTotals {
	return api.DigestTotals{
		Created:         t.Created,
		Closed:          t.Closed,
		Reopened:        t.Reopened,
		Commented:       t.Commented,
		Edited:          t.Edited,
		Assigned:        t.Assigned,
		Unassigned:      t.Unassigned,
		PrioritySet:     t.PrioritySet,
		PriorityCleared: t.PriorityCleared,
		Labeled:         t.Labeled,
		Unlabeled:       t.Unlabeled,
		Linked:          t.Linked,
		Unlinked:        t.Unlinked,
		Unblocked:       t.Unblocked,
		Deleted:         t.Deleted,
		Restored:        t.Restored,
		Other:           t.Other,
	}
}

func toAPIDigestActors(actors []db.DigestActorEntry) []api.DigestActorEntry {
	out := make([]api.DigestActorEntry, len(actors))
	for i, actor := range actors {
		issues := make([]api.DigestIssueActions, len(actor.Issues))
		for j, issue := range actor.Issues {
			issues[j] = api.DigestIssueActions{
				ProjectID:    issue.ProjectID,
				ProjectName:  issue.ProjectName,
				IssueUID:     issue.IssueUID,
				IssueShortID: issue.IssueShortID,
				Actions:      issue.Actions,
			}
		}
		out[i] = api.DigestActorEntry{
			Actor:  actor.Actor,
			Totals: toAPIDigestTotals(actor.Totals),
			Issues: issues,
		}
	}
	return out
}
