package issueapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

// registerDestructiveHandlers installs /actions/delete, /actions/restore, and
// /actions/purge. Delete and purge gate on the X-Kata-Confirm header per spec
// §4.4 / §3.5. Restore is reversible and idempotent so it ships unguarded.
func registerDestructiveHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "deleteIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/delete",
	}, func(ctx context.Context, in *api.DestructiveActionRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		// Idempotent re-delete must resolve a soft-deleted row.
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		project, perr := cfg.DB.ProjectByID(ctx, issue.ProjectID)
		if perr != nil {
			return nil, httpd.InternalAPIError(perr)
		}
		if err := validateConfirm(in.Confirm, "DELETE", project.Name, issue.ShortID); err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		updated, evt, changed, err := cfg.DB.SoftDeleteIssue(ctx, issue.ID, actor, in.Body.Reason)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "issue_not_found", "issue not found", "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, httpd.FederationReadOnlyError(err)
		}
		if errors.Is(err, db.ErrExternalRootContentOwned) {
			return nil, externalRootDeletionAPIError(project.Name, issue.ShortID)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "restoreIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/restore",
	}, func(ctx context.Context, in *api.RestoreRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		// Restore must resolve a soft-deleted row by short_id (§6).
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		updated, evt, changed, err := cfg.DB.RestoreIssue(ctx, issue.ID, actor)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "issue_not_found", "issue not found", "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, httpd.FederationReadOnlyError(err)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "purgeIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/purge",
	}, func(ctx context.Context, in *api.DestructiveActionRequest) (*api.PurgeResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		// Purge resolves soft-deleted rows so an operator can still confirm
		// the metadata before the irreversible removal.
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		project, perr := cfg.DB.ProjectByID(ctx, issue.ProjectID)
		if perr != nil {
			return nil, httpd.InternalAPIError(perr)
		}
		if err := validateConfirm(in.Confirm, "PURGE", project.Name, issue.ShortID); err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedHubIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		var reasonPtr *string
		if in.Body.Reason != "" {
			r := in.Body.Reason
			reasonPtr = &r
		}
		pl, err := cfg.DB.PurgeIssue(ctx, issue.ID, actor, reasonPtr)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "issue_not_found", "issue not found", "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
				return nil, api.NewError(409, "federated_admin_required", err.Error(), "", nil)
			}
			return nil, httpd.FederationReadOnlyError(err)
		}
		if errors.Is(err, db.ErrExternalRootContentOwned) {
			return nil, externalRootDeletionAPIError(project.Name, issue.ShortID)
		}
		if errors.Is(err, db.ErrFederationResetBlockedByPendingPush) {
			return nil, api.NewError(409, "federation_pending_delivery", "relay delivery is still pending", "sync the retained deliveries or explicitly revoke their enrollments before purging", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if pl.PurgeResetAfterEventID != nil {
			projects := pl.ResetProjectIDs
			if len(projects) == 0 {
				projects = []int64{pl.ProjectID}
			}
			for _, projectID := range projects {
				cfg.Publish().Reset(projectID, *pl.PurgeResetAfterEventID)
			}
			if err := refreshFederationBaselineAfterPurge(ctx, cfg, pl.ProjectID, actor); err != nil {
				return nil, httpd.InternalAPIError(err)
			}
		}
		out := &api.PurgeResponse{}
		out.Body.PurgeLog = pl
		return out, nil
	})
}

func refreshFederationBaselineAfterPurge(ctx context.Context, cfg httpd.Config, projectID int64, actor string) error {
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _, err := cfg.DB.RefreshProjectFederationBaseline(refreshCtx, projectID, actor)
	return err
}

// validateConfirm checks an X-Kata-Confirm header against the verb-specific
// expected value ("DELETE <project>#<short_id>" or
// "PURGE <project>#<short_id>"). Missing header → confirm_required; wrong
// value → confirm_mismatch.
func validateConfirm(got, verb, projectName, shortID string) error {
	return httpd.ValidateExactConfirm(got, fmt.Sprintf("%s %s#%s", verb, projectName, shortID))
}

func externalRootDeletionAPIError(projectName, shortID string) error {
	return api.NewError(409, "external_root_content_owned", "the issue is bound to an external root",
		"run kata bridge unbind "+shellquote.Quote(projectName+"#"+shortID)+" before deleting or purging it", nil)
}
