package daemon

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/roamsync"
)

func registerIssueSyncLinkHandlers(humaAPI huma.API, cfg ServerConfig) {
	const base = "/api/v1/projects/{project_id}/issue-sync/{provider}/"
	huma.Register(humaAPI, huma.Operation{OperationID: "linkIssueStatus", Method: http.MethodPost, Path: base + "link"}, func(ctx context.Context, in *api.LinkIssueStatusRequest) (*api.IssueStatusLinkResponse, error) {
		return changeIssueStatusLink(ctx, cfg, in.ProjectID, in.Provider, in.Body.IssueRef, in.Body.Actor, &in.Body.ExternalID)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "unlinkIssueStatus", Method: http.MethodPost, Path: base + "unlink"}, func(ctx context.Context, in *api.UnlinkIssueStatusRequest) (*api.IssueStatusLinkResponse, error) {
		return changeIssueStatusLink(ctx, cfg, in.ProjectID, in.Provider, in.Body.IssueRef, in.Body.Actor, nil)
	})
}

func changeIssueStatusLink(ctx context.Context, cfg ServerConfig, projectID int64, provider, ref, actor string, externalID *string) (*api.IssueStatusLinkResponse, error) {
	if err := ensureAttributedWriteAllowed(ctx); err != nil {
		return nil, err
	}
	links, ok := cfg.DB.(db.IssueStatusLinkStore)
	if provider != roamsync.Provider || !ok {
		return nil, api.NewError(http.StatusBadRequest, "link_unsupported", "provider does not support manual status links", "", nil)
	}
	actor, err := attributedActor(ctx, actor)
	if err != nil {
		return nil, err
	}
	project, err := activeProjectByID(ctx, cfg.DB, projectID)
	if err != nil {
		return nil, err
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, projectID, provider); err != nil {
		return nil, err
	}
	issue, err := activeIssueByRef(ctx, cfg.DB, projectID, ref, db.IncludeDeletedNo)
	if err != nil {
		return nil, err
	}
	p := db.IssueStatusLinkParams{ProjectID: projectID, ProjectUID: project.UID, IssueID: issue.ID, IssueUID: issue.UID, Actor: actor, StaleBefore: time.Now().Add(-issuesync.DefaultStaleLockTTL)}
	change, result := links.UnlinkIssueStatus, "unlinked"
	if externalID != nil {
		if err := roamsync.ValidateUID(*externalID); err != nil {
			return nil, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
		}
		target, err := roamDestination(cfg)
		if err != nil {
			return nil, err
		}
		b, err := issueSyncBindingByProjectProvider(ctx, cfg.DB, projectID, provider)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		if !target.Matches(b) {
			return nil, roamDestinationMismatch()
		}
		p.ExternalID = *externalID
		change, result = links.LinkIssueStatus, "linked"
	}
	m, events, err := change(ctx, p)
	switch {
	case errors.Is(err, db.ErrIssueSyncAlreadyRunning):
		return nil, api.NewError(http.StatusConflict, "issue_sync_already_running", "sync is running for this project", "Retry after the run finishes or its claim expires.", nil)
	case errors.Is(err, db.ErrExternalRootIssueSyncConflict):
		return nil, api.NewError(http.StatusConflict, "issue_sync_link_conflict", "issue already belongs to an external root", "", nil)
	case errors.Is(err, db.ErrNotFound):
		return nil, api.NewError(http.StatusNotFound, "issue_sync_link_not_found", "no status link was found for this issue", "", nil)
	case err != nil:
		return nil, issueSyncStorageError(err, provider)
	}
	if len(events) > 0 {
		cfg.Publish().Events(projectID, events)
	}
	return &api.IssueStatusLinkResponse{Body: api.IssueStatusLinkBody{Provider: provider, IssueUID: issue.UID, IssueRef: issue.ShortID, SourceKey: m.Source, ExternalID: m.ExternalID, Result: result}}, nil
}
