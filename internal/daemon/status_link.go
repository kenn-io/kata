package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func registerIssueStatusLinks(humaAPI huma.API, cfg ServerConfig) {
	const path = "/api/v1/projects/{project_id}/issue-sync/{provider}/issues/{ref}/"
	huma.Register(humaAPI, huma.Operation{OperationID: "linkIssueStatus", Method: http.MethodPost, Path: path + "link"}, func(ctx context.Context, in *api.LinkIssueStatusRequest) (*api.LinkIssueStatusResponse, error) {
		if strings.TrimSpace(in.Body.RemoteID) == "" {
			return nil, api.NewError(http.StatusBadRequest, "validation", "remote_id must not be empty", "", nil)
		}
		return changeIssueStatusLink(ctx, cfg, in.ProjectID, in.Provider, in.Ref, in.SourceKey, in.Body.Actor, in.Body.RemoteID)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "unlinkIssueStatus", Method: http.MethodPost, Path: path + "unlink"}, func(ctx context.Context, in *api.UnlinkIssueStatusRequest) (*api.LinkIssueStatusResponse, error) {
		return changeIssueStatusLink(ctx, cfg, in.ProjectID, in.Provider, in.Ref, in.SourceKey, in.Body.Actor, "")
	})
}

func changeIssueStatusLink(ctx context.Context, cfg ServerConfig, projectID int64, provider, ref, source, actor, remoteID string) (*api.LinkIssueStatusResponse, error) {
	if err := ensureAttributedWriteAllowed(ctx); err != nil {
		return nil, err
	}
	provider, err := validateIssueSyncProvider(provider)
	if err != nil {
		return nil, err
	}
	actor, err = attributedActor(ctx, actor)
	if err != nil {
		return nil, err
	}
	if _, err := activeProjectByID(ctx, cfg.DB, projectID); err != nil {
		return nil, err
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, projectID, provider); err != nil {
		return nil, err
	}
	issue, err := activeIssueByRef(ctx, cfg.DB, projectID, ref, db.IncludeDeletedNo)
	if err != nil {
		return nil, err
	}
	b, err := resolveIssueSyncBinding(ctx, cfg.DB, projectID, provider, source)
	if err != nil {
		return nil, issueSyncStorageError(err, provider)
	}
	in := db.IssueStatusLink{Binding: b, Issue: issue, Actor: actor, StaleBefore: time.Now().UTC().Add(-issuesync.DefaultStaleLockTTL)}
	if remoteID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		adapter := issuePublishAdapter(cfg, provider)
		if adapter == nil {
			return nil, api.NewError(http.StatusBadRequest, "issue_sync_link_unavailable", "provider cannot verify status links", "", nil)
		}
		session, err := adapter.OpenPublish(ctx, b)
		if err != nil || session == nil {
			return nil, api.NewError(http.StatusBadGateway, "issue_sync_remote_unavailable", "cannot open the selected source", "Check provider access.", nil)
		}
		remote, err := session.ReadCreated(ctx, db.IssuePublicationRemote{ExternalID: remoteID})
		if err != nil {
			return nil, issueStatusLinkRemoteError(err, provider)
		}
		in.Remote = &remote
	}
	mapping, events, err := cfg.DB.ChangeIssueStatusLink(ctx, in)
	if errors.Is(err, db.ErrIssueStatusLinkNotFound) {
		return nil, api.NewError(http.StatusNotFound, "issue_sync_not_found", "status link not found", "", nil)
	}
	if errors.Is(err, db.ErrIssueStatusConflict) || errors.Is(err, db.ErrExternalRootIssueSyncConflict) {
		return nil, api.NewError(http.StatusConflict, "issue_sync_link_conflict", err.Error(), "", nil)
	}
	if err != nil {
		return nil, issuePublishError(err, provider, "")
	}
	cfg.Publish().Events(projectID, events)
	out := api.ImportMappingStatusOut{ID: mapping.ID, Source: b.SourceKey, ExternalID: mapping.ExternalID, Status: issue.Status}
	if in.Remote != nil {
		out.Status = in.Remote.Status
	}
	return &api.LinkIssueStatusResponse{Body: api.LinkIssueStatusResponseBody{Mapping: out}}, nil
}

func issueStatusLinkRemoteError(err error, provider string) error {
	if validation := issuesync.PublicationValidationError(err, provider); validation != nil {
		return publicationValidationResponse(validation)
	}
	if status, ok := errors.AsType[*issuesync.StatusError](err); ok && !status.AuthFailure && !status.RateLimited && (status.HTTPStatus == http.StatusNotFound || status.HTTPStatus == http.StatusGone) {
		return api.NewError(http.StatusNotFound, "issue_sync_remote_not_found", "task not found in the selected source", "Check the remote ID and selected source.", nil)
	}
	return api.NewError(http.StatusBadGateway, "issue_sync_remote_unavailable", "cannot verify task in the selected source", "Check the remote ID and provider access.", nil)
}

func publicationValidationResponse(validation *issuesync.PublishError) error {
	message, hint, _ := validation.ValidationDetails()
	return api.NewError(http.StatusBadRequest, validation.Code, message, hint, nil)
}
