package syncapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
)

func registerIssuePublishHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{OperationID: "publishIssue", Method: "POST", Path: "/api/v1/projects/{project_id}/issue-sync/{provider}/publish"}, func(ctx context.Context, in *api.PublishIssueRequest) (*api.PublishIssueResponse, error) {
		return publishIssue(ctx, cfg, in, "publish")
	})
	for _, op := range []string{"link", "unlink"} {
		huma.Register(humaAPI, huma.Operation{OperationID: op + "IssueStatus", Method: "POST", Path: "/api/v1/projects/{project_id}/issue-sync/{provider}/" + op}, func(ctx context.Context, in *api.IssueStatusLinkRequest) (*api.PublishIssueResponse, error) {
			body := api.PublishIssueRequestBody{IssueRef: in.Body.IssueRef, Actor: in.Body.Actor}
			if err := validateStatusLink(op, in.Provider, in.Body.RemoteID); err != nil {
				return nil, err
			}
			if op == "link" {
				body.Adopt = in.Body.RemoteID
			}
			return publishIssue(ctx, cfg, &api.PublishIssueRequest{ProjectID: in.ProjectID, Provider: in.Provider, Body: body}, op)
		})
	}
}

// validateStatusLink rejects link and unlink requests that could never succeed.
// An unlink may not send remote_id at all, even an empty one.
func validateStatusLink(op, provider string, remoteID *string) error {
	message := ""
	switch {
	case strings.EqualFold(strings.TrimSpace(provider), "gitlab"):
		message = "GitLab has no links."
	case (op == "link") != (remoteID != nil), remoteID != nil && strings.TrimSpace(*remoteID) == "":
		message = "link requires remote_id; unlink does not accept it."
	default:
		return nil
	}
	return api.NewError(http.StatusBadRequest, "validation", message, "", nil)
}

func publishIssue(ctx context.Context, cfg httpd.Config, in *api.PublishIssueRequest, op string) (*api.PublishIssueResponse, error) {
	if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
		return nil, err
	}
	provider, err := validateIssueSyncProvider(in.Provider)
	if err != nil {
		return nil, err
	}
	b := in.Body
	if (b.Adopt != nil && strings.TrimSpace(*b.Adopt) == "") || (b.Adopt != nil && b.ResolveNotCreated) || (b.ResolveNotCreated && (strings.TrimSpace(b.Attempt) == "" || strings.TrimSpace(b.Message) == "")) || (!b.ResolveNotCreated && (b.Attempt != "" || b.Message != "")) {
		return nil, api.NewError(http.StatusBadRequest, "invalid_publish_request", "use --adopt or --resolve-not-created; resolution requires --attempt and --message", "", nil)
	}
	actor, err := httpd.AttributedActor(ctx, b.Actor)
	if err != nil {
		return nil, err
	}
	if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
		return nil, err
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, provider); err != nil {
		return nil, err
	}
	include := db.IncludeDeletedNo
	if op == "unlink" {
		include = db.IncludeDeletedYes
	}
	issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, b.IssueRef, include)
	if err != nil {
		return nil, err
	}
	publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: cfg.DB, Adapter: issuePublishAdapter(cfg, provider), EventSink: githubSyncEventSink(cfg)})
	adopt := ""
	if b.Adopt != nil {
		adopt = *b.Adopt
	}
	req := issuesync.PublishRequest{Link: op == "link", ProjectID: in.ProjectID, IssueID: issue.ID, Provider: provider, Actor: actor, Adopt: adopt, ResolveNotCreated: b.ResolveNotCreated, AttemptUID: b.Attempt, Message: b.Message}
	var result issuesync.PublishResult
	if op == "unlink" {
		result, err = publisher.Unlink(ctx, issue, provider, actor)
	} else {
		result, err = publisher.Publish(ctx, req)
	}
	if err != nil {
		if op != "publish" && errors.Is(err, db.ErrImportValidation) {
			return nil, api.NewError(http.StatusBadRequest, "validation", strings.TrimPrefix(err.Error(), db.ErrImportValidation.Error()+": "), "", nil)
		}
		return nil, issuePublishError(err, provider, b.Attempt)
	}
	return &api.PublishIssueResponse{Body: api.PublishIssueResponseBody{Provider: result.Provider, IssueUID: result.IssueUID, IssueRef: result.IssueRef, SourceKey: result.SourceKey, ExternalID: result.ExternalID, URL: result.URL, Result: result.Result}}, nil
}
func issuePublishAdapter(cfg httpd.Config, provider string) issuesync.PublishAdapter {
	switch provider {
	case "github":
		return githubsync.NewPublishAdapter(githubSyncFetcher(cfg))
	case "notion":
		return notionsync.NewAdapter(cfg.DB, notionSyncFetcher(cfg))
	case "linear":
		return linearsync.NewAdapter(cfg.DB, linearSyncFetcher(cfg))
	case "plane":
		return planesync.NewAdapter(cfg.DB, planeSyncFetcher(cfg))
	case "ticktick":
		return tickticksync.NewAdapter(cfg.DB, tickTickSyncFetcher(cfg))
	case "todoist":
		return todoistsync.NewAdapter(cfg.DB, todoistSyncFetcher(cfg))
	case "twenty":
		return twentysync.NewAdapter(cfg.DB, twentySyncFetcher(cfg))
	default:
		return nil
	}
}
func issuePublishError(err error, provider, attempt string) error {
	if publication, ok := errors.AsType[*issuesync.PublishError](err); ok && publication.Code == "publication_attempt_mismatch" {
		return issuePublicationAttemptMismatchError(attempt, publication.Pending)
	}
	if pending, ok := errors.AsType[*db.IssuePublicationPendingError](err); ok {
		return httpd.IssuePublicationPendingError(pending)
	}
	if publication, ok := errors.AsType[*issuesync.PublishError](err); ok {
		if publication.Code == "restore_adoption_requires_disabled_binding" {
			return api.NewError(http.StatusConflict, publication.Code, "Disable sync before adopting a restored issue with --adopt.", "", nil)
		}
		if message, hint, known := publication.ValidationDetails(); known {
			return api.NewError(http.StatusBadRequest, publication.Code, message, hint, nil)
		}
		status := http.StatusConflict
		if publication.Code == "invalid_publish_request" {
			status = http.StatusBadRequest
		}
		return api.NewError(status, publication.Code, strings.ReplaceAll(publication.Code, "_", " "), "Check the binding, provider access, and any task ID you gave; inspect sync status before retrying.", nil)
	}
	if errors.Is(err, db.ErrIssueSyncAlreadyRunning) {
		return issueSyncRunError(err)
	}
	return issueSyncStorageError(err, provider)
}

// issuePublicationAttemptMismatchError keeps a stale resolution from turning
// into a ready command for a newer attempt whose provider state is uninspected.
func issuePublicationAttemptMismatchError(attempt string, p *db.IssuePublicationPendingError) error {
	if p == nil {
		return api.NewError(http.StatusConflict, "publication_attempt_mismatch", fmt.Sprintf("Attempt %s is not pending; nothing needs resolving.", attempt), "Inspect sync status before retrying.", nil)
	}
	return api.NewError(http.StatusConflict, "publication_attempt_mismatch",
		fmt.Sprintf("Attempt %s is not the pending publication (%s, %s).", attempt, p.AttemptUID, p.Phase),
		"Inspect the provider for the pending attempt before resolving it; evidence about an earlier attempt does not cover it.",
		map[string]any{"attempt_uid": p.AttemptUID, "provider": p.Provider, "issue_uid": p.IssueUID, "phase": p.Phase})
}
