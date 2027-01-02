package issueapi

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// registerMoveHandlers installs POST /api/v1/projects/{project_id}/issues/{ref}/actions/move.
func registerMoveHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "moveIssue",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/actions/move",
	}, moveIssueHandler(cfg))
}

func moveIssueHandler(cfg httpd.Config) func(context.Context, *api.MoveIssueRequest) (*api.MoveIssueResponse, error) {
	return func(ctx context.Context, in *api.MoveIssueRequest) (*api.MoveIssueResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if in.Body.ToProjectUID == "" {
			return nil, api.NewError(400, "validation", "to_project_uid must be non-empty", "", nil)
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, nil, []string{in.Body.ToProjectUID}, false)
		if err != nil {
			return nil, err
		}
		var rev int64
		if !in.Body.DryRun || in.IfMatch != "" {
			rev, err = httpd.ParseIfMatchRevision(in.IfMatch)
			if err != nil {
				return nil, err
			}
		}

		iss, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if in.Body.DryRun && in.IfMatch == "" {
			rev = iss.Revision
		}
		tgt, err := httpd.ActiveProjectByUID(ctx, cfg.DB, in.Body.ToProjectUID)
		if err != nil {
			return nil, err
		}
		if tgt.ID == iss.ProjectID {
			return nil, api.NewError(400, "same_project",
				"to_project_uid resolves to the issue's current project", "", nil)
		}

		move := db.MoveIssueProjectIn{
			IssueID:       iss.ID,
			FromProjectID: iss.ProjectID,
			ToProjectID:   tgt.ID,
			IfMatchRev:    rev,
			Actor:         actor,
			DryRun:        true,
			Single:        in.Body.Single,
			AuthorizeProjects: func(uids []string) error {
				_, err := httpd.AuthorizeHostProjectScope(ctx, nil, uids, false)
				return err
			},
		}
		res, err := cfg.DB.MoveIssueProject(ctx, move)
		if err == nil {
			for _, issue := range res.Issues {
				if err := claimapi.RequireFederatedIssueClaimWithRefresh(ctx, cfg, issue, actor, !in.Body.DryRun); err != nil {
					return nil, err
				}
			}
			if !in.Body.DryRun {
				move.DryRun = false
				move.ExpectedIssueIDs = make([]int64, len(res.Issues))
				for i, issue := range res.Issues {
					move.ExpectedIssueIDs[i] = issue.ID
				}
				res, err = cfg.DB.MoveIssueProject(ctx, move)
			}
		}
		if errors.Is(err, db.ErrIssueMoveTreeChanged) {
			return nil, api.NewError(409, "issue_move_tree_changed", "issue subtree changed during claim validation", "retry the move to validate the current subtree", nil)
		}
		if err != nil {
			return nil, moveIssueAPIError(err)
		}
		cfg.Publish().EventsByProject(res.Events)
		out := &api.MoveIssueResponse{}
		out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
		out.Body.Issue = res.Issue
		out.Body.Issues = res.Issues
		out.Body.EventID = res.EventID
		out.Body.Changed = !in.Body.DryRun
		if !in.Body.DryRun {
			out.Body.NewShortID = &res.NewShortID
		}
		return out, nil
	}
}

// moveIssueAPIError maps a refused move. A descendant's refusal keeps its rule's
// error code and names that descendant so the caller can resolve it.
func moveIssueAPIError(err error) error {
	apiErr := moveIssueRuleAPIError(err)
	descendant, ok := errors.AsType[*db.IssueMoveDescendantError](err)
	if !ok || apiErr.Status >= 500 {
		return apiErr
	}
	ref := descendant.Descendant.ProjectName + "#" + descendant.Descendant.ShortID
	data := maps.Clone(apiErr.Data)
	if data == nil {
		data = map[string]any{}
	}
	data["descendant"] = descendant.Descendant
	return api.NewError(apiErr.Status, apiErr.Code, "descendant "+ref+": "+apiErr.Message, apiErr.Hint, data)
}

func moveIssueRuleAPIError(err error) *api.APIError {
	if errors.Is(err, db.ErrIssueMoveDescendantArchived) {
		return api.NewError(409, "issue_move_descendant_archived",
			"issue is in an archived project", "restore its project or remove its parent link before moving the subtree", nil)
	}
	if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
		return api.NewError(412, "revision_conflict",
			fmt.Sprintf("issue revision is %d", conflict.CurrentRevision), "", nil)
	}
	if _, ok := errors.AsType[*db.RecurrencePinnedError](err); ok {
		// The web dialog shows only the message, and a small terminal cuts a longer one.
		return api.NewError(409, "recurrence_pinned",
			"can't move: repeat history stays here even if repeats stop. Create a new issue in the other project. To move a parent, unlink repeating subtasks", "", nil)
	}
	if parentErr, ok := errors.AsType[*db.NativeRecurringParentPinnedError](err); ok {
		return api.NewError(409, "recurring_parent_pinned",
			parentErr.Error(), "the job and parent must stay in the same project", nil)
	}
	if syncErr, ok := errors.AsType[*db.IssueMoveSyncError](err); ok {
		return api.NewError(409, "issue_move_sync_conflict",
			syncErr.Error(), "disabling sync does not make the issue movable", nil)
	}
	if errors.Is(err, db.ErrFederatedMoveResetInProgress) {
		return api.NewError(409, "federation_reset_in_progress",
			db.ErrFederatedMoveResetInProgress.Error(),
			"wait for federation sync to finish, then retry the move", nil)
	}
	if collision, ok := errors.AsType[*db.ProjectMergeImportMappingCollisionError](err); ok {
		return api.NewError(409, "issue_move_import_mapping_collision",
			"issue has import mappings that already exist in the target project",
			"resolve import mapping collisions before moving", map[string]any{"mappings": collision.Mappings})
	}
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(404, "issue_not_found", "issue not found", "", nil)
	}
	mapped := httpd.ExternalRootConflictError(err)
	if mapped == nil {
		mapped = httpd.FederationReadOnlyError(err)
	}
	if mapped == nil {
		mapped = httpd.InternalAPIError(err)
	}
	if apiErr, ok := errors.AsType[*api.APIError](mapped); ok {
		return apiErr
	}
	return api.NewError(500, "internal", "internal error", "", nil)
}
