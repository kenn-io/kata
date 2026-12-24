package issueapi

import (
	"context"
	"errors"
	"slices"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func rejectPriorityLabels(labels []string, useInstead string) error {
	if slices.ContainsFunc(labels, db.IsPriorityLabel) {
		return api.NewError(400, "validation", "use the priority field: "+useInstead, "", nil)
	}
	return nil
}

func registerPriorityHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "setIssuePriority",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/priority",
	}, func(ctx context.Context, in *api.PriorityRequest) (*api.MutationResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		ifMatchRev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		if err := httpd.ValidatePriorityRange(in.Body.Priority); err != nil {
			return nil, err
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		updated, evt, changed, err := cfg.DB.UpdatePriorityGuarded(ctx, db.UpdatePriorityParams{
			IssueID: issue.ID, Priority: in.Body.Priority, Actor: actor, IfMatchRev: ifMatchRev,
		})
		if err != nil {
			if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, httpd.IssueRevisionConflictError(conflict.CurrentRevision)
			}
			if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			cfg.Publish().Event(evt.ProjectID, *evt)
		}
		evt, err = httpd.ScopedMutationEvent(ctx, cfg.DB, evt)
		if err != nil {
			return nil, err
		}
		out := &api.MutationResponse{}
		out.Body.Issue = updated
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})
}
