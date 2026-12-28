package projectapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

// Register adds the routes for projects, their members, API tokens, and the
// identity of this instance and its caller.
func Register(humaAPI huma.API, _ *http.ServeMux, cfg httpd.Config) {
	registerInstanceHandlers(humaAPI, cfg)
	registerTokenHandlers(humaAPI, cfg)
	registerProjectAccessHandlers(humaAPI, cfg)
	registerProjectsHandlers(humaAPI, cfg)
	registerAuthorRewriteHandlers(humaAPI, cfg)
}

// projectNameExistsError reports a rename to a taken name. It identifies the
// project that holds the name only to a caller who may read that project.
func projectNameExistsError(ctx context.Context, store db.Storage, name string) error {
	owner, hint := "another project", ""
	p, err := store.ProjectByNameIncludingArchived(ctx, name)
	if err == nil && httpd.CanSeeProject(ctx, p) {
		owner = fmt.Sprintf("project #%d", p.ID)
		if p.DeletedAt != nil {
			owner = "archived " + owner
			hint = "an archived project keeps its name until it is purged; pick a different name"
		}
	}
	return api.NewError(409, "project_name_exists",
		fmt.Sprintf("project name %q is already used by %s", name, owner), hint, nil)
}

// projectOutForCaller gives an issue-scoped credential the restricted project
// projection that the project read returns, and everyone else the full one.
func projectOutForCaller(ctx context.Context, p db.Project) api.ProjectOut {
	if httpd.IssueScopeFromContext(ctx) != nil {
		return httpd.ScopedProjectOut(p)
	}
	return httpd.DbProjectToOut(p)
}

// registerProjectsHandlers installs project-scoped routes (resolve, init, list,
// show) on humaAPI. Resolution and init semantics live entirely on the daemon
// per spec §2.4 so all clients (CLI, TUI, future) see identical behavior.
func registerProjectsHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "readProjectByName",
		Method:      "GET",
		Path:        httpd.PathProjectResolve,
	}, func(ctx context.Context, in *api.ReadProjectByNameRequest) (*api.ResolveProjectResponse, error) {
		out, err := resolveByName(ctx, cfg.DB, in.Name)
		if err != nil {
			return nil, httpd.HideMissingProject(ctx, err)
		}
		if _, err := httpd.AuthorizeHostProjectScope(ctx, []int64{out.Project.ID}, nil, false); err != nil {
			return nil, err
		}
		return &api.ResolveProjectResponse{Body: *out}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "resolveProject",
		Method:      "POST",
		Path:        httpd.PathProjectResolve,
	}, func(ctx context.Context, in *api.ResolveProjectRequest) (*api.ResolveProjectResponse, error) {
		if httpd.IssueScopeFromContext(ctx) != nil {
			name := strings.TrimSpace(in.Body.Name)
			if name == "" && in.Body.Alias == nil {
				return nil, api.NewError(http.StatusForbidden, "scoped_operation_forbidden",
					"operation is not available to an issue-scoped credential", "", nil)
			}
			var project db.Project
			var err error
			if input := in.Body.Alias; input != nil {
				alias, lookupErr := cfg.DB.AliasByIdentity(ctx, input.Identity)
				if lookupErr == nil {
					project, err = cfg.DB.ProjectByID(ctx, alias.ProjectID)
				} else if !errors.Is(lookupErr, db.ErrNotFound) {
					return nil, httpd.InternalAPIError(lookupErr)
				} else if name == "" {
					return nil, api.NewError(404, "project_not_initialized", "project not initialized", "", nil)
				}
			}
			if project.ID == 0 && err == nil {
				project, err = cfg.DB.ProjectByName(ctx, name)
			}
			if errors.Is(err, db.ErrNotFound) {
				return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
			}
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
				return nil, err
			}
			_, issueIDs, err := httpd.IssueScopedMembership(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			if len(issueIDs) == 0 {
				return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
			}
			out := api.ProjectResolveBody{Project: httpd.ScopedProjectOut(project)}
			return &api.ResolveProjectResponse{Body: out}, nil
		}
		principal, authenticated := httpd.PrincipalFromContext(ctx)
		if authenticated && principal.Kind == httpd.PrincipalBootstrap &&
			in.Body.Alias != nil && strings.TrimSpace(in.Body.StartPath) == "" {
			// Bootstrap may resolve an existing alias, or fall back to the
			// supplied project name, without attaching a first-seen alias.
			out, err := resolveByAliasInput(ctx, cfg.DB, in.Body.Alias, in.Body.Name, false)
			if err != nil {
				return nil, err
			}
			return &api.ResolveProjectResponse{Body: *out}, nil
		}
		// Remote clients resolve by name or alias. Never walk the daemon's
		// filesystem or attach a first-seen alias for anonymous readers.
		readonly := httpd.InsecureReadonlyRequest(ctx)
		if readonly && strings.TrimSpace(in.Body.StartPath) != "" {
			return nil, api.NewError(http.StatusUnauthorized, "auth_required",
				"project lookup by server path requires authentication", "", nil)
		}
		allowAttach := !readonly && (!authenticated || !principal.ReadOnly())
		if allowAttach && resolveProjectRequestCanMutate(in) {
			if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
				return nil, err
			}
		}
		out, err := resolveProject(ctx, cfg.DB, in.Body.Alias, in.Body.Name, in.Body.StartPath, allowAttach)
		if err != nil {
			return nil, err
		}
		return &api.ResolveProjectResponse{Body: *out}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "initProject",
		Method:      "POST",
		Path:        "/api/v1/projects",
	}, func(ctx context.Context, in *api.InitProjectRequest) (*api.InitProjectResponse, error) {
		if err := ensureWebLocalProjectInitAllowed(ctx, in); err != nil {
			return nil, err
		}
		actor, err := ProjectMutationActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		out, mutation, created, initErr := InitProject(ctx, cfg.DB, in, actor)
		if err := FinishProjectInit(cfg, mutation, initErr); err != nil {
			return nil, err
		}
		resp := &api.InitProjectResponse{}
		if principal, ok := httpd.PrincipalFromContext(ctx); ok && principal.Kind == httpd.PrincipalWebLocal && in.Body.StartPath != "" {
			if _, err := config.EnsureGitignoreEntry(out.WorkspaceRoot, ".kata.local.toml"); err != nil {
				resp.Body.Warning = "Add .kata.local.toml to .gitignore manually."
			}
		}
		resp.Body.ProjectResolveBody = *out
		resp.Body.Created = created
		return resp, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listProjects",
		Method:      "GET",
		Path:        "/api/v1/projects",
	}, func(ctx context.Context, in *struct {
		Include string `query:"include"`
	}) (*api.ListProjectsResponse, error) {
		if httpd.IssueScopeFromContext(ctx) != nil {
			project, issueIDs, err := httpd.IssueScopedMembership(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			out := &api.ListProjectsResponse{}
			out.Body.Projects = []api.ProjectOut{}
			if len(issueIDs) > 0 {
				out.Body.Projects = append(out.Body.Projects, httpd.ScopedProjectOut(project))
			}
			return out, nil
		}
		var (
			ps  []db.Project
			err error
		)
		if httpd.IncludeContains(in.Include, "archived") {
			ps, err = cfg.DB.ListProjectsIncludingArchived(ctx)
		} else {
			ps, err = cfg.DB.ListProjects(ctx)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		outs := make([]api.ProjectOut, len(ps))
		for i, p := range ps {
			outs[i] = httpd.DbProjectToOut(p)
		}
		if httpd.IncludeContains(in.Include, "stats") {
			stats, err := cfg.DB.BatchProjectStats(ctx)
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			for i, p := range ps {
				if s, ok := stats[p.ID]; ok {
					outs[i].Stats = &api.ProjectStatsOut{
						Open:        s.Open,
						Closed:      s.Closed,
						LastEventAt: s.LastEventAt,
					}
				}
			}
		}
		if httpd.IncludeContains(in.Include, "aliases") {
			aliases, err := cfg.DB.BatchProjectAliases(ctx)
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			for i, p := range ps {
				if p.DeletedAt != nil {
					continue
				}
				if list := aliases[p.ID]; len(list) > 0 {
					outs[i].Aliases = list
				} else {
					outs[i].Aliases = []db.ProjectAlias{}
				}
			}
		}
		out := &api.ListProjectsResponse{}
		out.Body.Projects = outs
		return out, nil
	})

	// /reset-counter endpoint removed: spec §9.5 drops the per-project
	// issue counter, so there is no value to reset.

	huma.Register(humaAPI, huma.Operation{
		OperationID: "showProject",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}",
	}, func(ctx context.Context, in *struct {
		ProjectID int64 `path:"project_id"`
	}) (*api.ShowProjectResponse, error) {
		p, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		if httpd.IssueScopeFromContext(ctx) != nil {
			_, issueIDs, err := httpd.IssueScopedMembership(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			if len(issueIDs) == 0 {
				return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
			}
			out := &api.ShowProjectResponse{}
			out.Body.Project = httpd.ScopedProjectOut(p)
			return out, nil
		}
		aliases, err := cfg.DB.ProjectAliases(ctx, p.ID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.ShowProjectResponse{}
		out.Body.Project = httpd.DbProjectToOut(p)
		out.Body.Aliases = aliases
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "mergeProject",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/merge",
	}, func(ctx context.Context, in *api.MergeProjectRequest) (*api.MergeProjectResponse, error) {
		actor, err := ProjectMutationActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if in.Body.SourceProjectID == 0 {
			return nil, api.NewError(400, "validation", "source_project_id required", "", nil)
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{in.Body.SourceProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		targetName := strings.TrimSpace(in.Body.TargetName)
		var namePtr *string
		if targetName != "" {
			if err := config.ValidateProjectName(targetName); err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
			namePtr = &targetName
		}
		merged, err := cfg.DB.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: in.Body.SourceProjectID,
			TargetProjectID: in.ProjectID,
			TargetName:      namePtr,
			Actor:           actor,
			Access:          httpd.CronRequestAccess(ctx),
		})
		if errors.Is(err, db.ErrCronPermissionDenied) {
			return nil, httpd.CronPermissionAPIError(err, 403)
		}
		if errors.Is(err, db.ErrProjectMergeSameProject) {
			return nil, api.NewError(400, "validation", "cannot merge a project into itself", "", nil)
		}
		// project_merge_issue_number_collision is gone — short_id collisions
		// auto-extend in the db layer (spec §9.4).
		if mappingCollision, ok := errors.AsType[*db.ProjectMergeImportMappingCollisionError](err); ok {
			return nil, api.NewError(409, "project_merge_import_mapping_collision",
				"source and target have overlapping import mappings",
				"resolve import mapping collisions before merging", map[string]any{"mappings": mappingCollision.Mappings})
		}
		if errors.Is(err, db.ErrProjectNameExists) {
			return nil, projectNameExistsError(ctx, cfg.DB, targetName)
		}
		if errors.Is(err, db.ErrProjectMergeArchivedSource) {
			return nil, api.NewError(409, "project_merge_archived_source",
				"source project is archived", "", nil)
		}
		if errors.Is(err, db.ErrProjectMergeArchivedTarget) {
			return nil, api.NewError(409, "project_merge_archived_target",
				"target project is archived", "", nil)
		}
		if errors.Is(err, db.ErrFederationProjectIdentityRequired) {
			return nil, api.NewError(409, "federation_project_identity_required", err.Error(),
				"leave the joined projects that still expose this move history before purging or merging the former project", nil)
		}
		if errors.Is(err, db.ErrProjectMergeFederationBinding) {
			return nil, api.NewError(409, "project_merge_federation_binding",
				"cannot merge federated projects", "", nil)
		}
		if errors.Is(err, db.ErrProjectMergeIssueSyncBinding) {
			return nil, api.NewError(409, "project_merge_issue_sync_binding",
				"cannot merge projects with issue sync bindings", "", nil)
		}
		if cronErr, ok := errors.AsType[*db.CronMergeAccessPolicyError](err); ok {
			grants := "cron " + strings.Join(cronErr.Grants, " and ") + " grant"
			if len(cronErr.Grants) > 1 {
				grants += "s"
			}
			return nil, api.NewError(409, "project_merge_access_policy",
				"merge would widen the source project's "+grants,
				"narrow the target's "+grants+" to teams the source's grant names, then merge", nil)
		}
		if errors.Is(err, db.ErrProjectMergeAccessPolicy) {
			return nil, api.NewError(409, "project_merge_access_policy",
				"merge would widen the source project's team-restricted visibility",
				"give the target the same teams-only access policy as the source, then merge", nil)
		}
		if pause, ok := errors.AsType[*db.CronPauseMergeError](err); ok {
			return nil, api.NewError(409, "project_merge_cron_paused", pause.Error(),
				fmt.Sprintf("on the same daemon, pause the target with kata cron pause --project id:%d, or resume the source with kata cron resume --project id:%d, then merge", in.ProjectID, in.Body.SourceProjectID), nil)
		}
		if passover, ok := errors.AsType[*db.CronPassoverMergeError](err); ok {
			hint := fmt.Sprintf("repair it with kata cron job resume %s --discard-missed --project id:%d, then merge; this also resumes the job if it is paused", passover.JobUID, in.Body.SourceProjectID)
			if passover.ProjectWide {
				hint = fmt.Sprintf("repair it with kata cron resume --discard-missed --project id:%d, then merge; this resumes the project if it is paused and discards missed runs for every job in it", in.Body.SourceProjectID)
			}
			return nil, api.NewError(409, "project_merge_cron_passover", err.Error(), hint, nil)
		}
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if merged.MetadataEvent != nil {
			httpd.DeliverProjectMutation(cfg, merged.MetadataEvent)
		}
		httpd.DeliverProjectMutation(cfg, &merged.Event)
		cfg.Publish().Reset(in.Body.SourceProjectID, merged.Event.ID)
		extensions := make([]api.MergeShortIDExtension, 0, len(merged.ShortIDExtensions))
		for _, ext := range merged.ShortIDExtensions {
			extensions = append(extensions, api.MergeShortIDExtension{
				UID:              ext.UID,
				PreMergeShortID:  ext.PreMergeShortID,
				PostMergeShortID: ext.PostMergeShortID,
			})
		}
		return &api.MergeProjectResponse{Body: api.MergeProjectResultOut{
			Source:            httpd.DbProjectToOut(merged.Source),
			Target:            httpd.DbProjectToOut(merged.Target),
			IssuesMoved:       merged.IssuesMoved,
			AliasesMoved:      merged.AliasesMoved,
			EventsMoved:       merged.EventsMoved,
			PurgeLogsMoved:    merged.PurgeLogsMoved,
			ShortIDExtensions: extensions,
		}}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "removeProject",
		Method:      "DELETE",
		Path:        "/api/v1/projects/{project_id}",
	}, func(ctx context.Context, in *api.RemoveProjectRequest) (*api.RemoveProjectResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Actor)
		if err != nil {
			return nil, err
		}
		project, evt, err := cfg.DB.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: in.ProjectID, Actor: actor, Force: in.Force,
		})
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		case errors.Is(err, db.ErrProjectAlreadyArchived):
			return nil, api.NewError(409, "project_already_archived",
				"project is already archived", "", nil)
		case errors.Is(err, db.ErrFederationResetBlockedByPendingPush), errors.Is(err, db.ErrFederationResetBlockedByDownstream):
			return nil, replica.FederationReplicaAPIError(err)
		}
		if openErr, ok := errors.AsType[*db.ProjectHasOpenIssuesError](err); ok {
			return nil, api.NewError(409, "project_has_open_issues",
				"project has open issues",
				"close or purge the open issues first, or pass --force",
				map[string]any{"open_issues": openErr.OpenIssues})
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Event(project.ID, *evt)
		out := &api.RemoveProjectResponse{}
		out.Body.Project = httpd.DbProjectToOut(project)
		out.Body.Event = evt
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "purgeProject",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/actions/purge",
	}, func(ctx context.Context, in *api.ProjectPurgeRequest) (*api.ProjectPurgeResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		// Archived-inclusive lookup: purge requires an archived project, so
		// ActiveProjectByID (which 404s archived rows) must not be used.
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if err := httpd.ValidateExactConfirm(in.Confirm, "PURGE "+project.Name); err != nil {
			return nil, err
		}
		var reasonPtr *string
		if in.Body.Reason != "" {
			r := in.Body.Reason
			reasonPtr = &r
		}
		pl, err := cfg.DB.PurgeProject(ctx, db.PurgeProjectParams{
			ProjectID: in.ProjectID, Actor: actor, Reason: reasonPtr,
		})
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		case errors.Is(err, db.ErrProjectNotArchived):
			return nil, api.NewError(409, "project_not_archived",
				"project is not archived",
				fmt.Sprintf("run `kata projects remove id:%d` first", project.ID), nil)
		}
		if errors.Is(err, db.ErrFederationProjectIdentityRequired) {
			return nil, api.NewError(409, "federation_project_identity_required", err.Error(),
				"leave the joined projects that still expose this move history before purging or merging the former project", nil)
		}
		if fedErr, ok := errors.AsType[*db.ProjectFederatedError](err); ok {
			hint := fmt.Sprintf("run `kata federation leave id:%d` first", project.ID)
			if fedErr.Role == db.FederationRoleHub {
				hint = "remove federation before purging (hub teardown is not yet supported)"
			}
			return nil, api.NewError(409, "project_federated",
				fedErr.Error(), hint, map[string]any{"role": string(fedErr.Role)})
		}
		if errors.Is(err, db.ErrExternalRootContentOwned) {
			return nil, api.NewError(409, "external_root_content_owned",
				"the project contains an active external root binding",
				"run `kata bridge unbind <issue-ref>` for every bound issue before purging the project", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if pl.PurgeResetAfterEventID != nil {
			for _, projectID := range pl.ResetProjectIDs {
				cfg.Publish().Reset(projectID, *pl.PurgeResetAfterEventID)
			}
		}
		out := &api.ProjectPurgeResponse{}
		out.Body.ProjectPurgeLog = pl
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "restoreProject",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/restore",
	}, func(ctx context.Context, in *api.RestoreProjectRequest) (*api.RestoreProjectResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Actor)
		if err != nil {
			return nil, err
		}
		project, evt, changed, err := cfg.DB.RestoreProject(ctx, in.ProjectID, actor)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if changed && evt != nil {
			httpd.RecordProjectAccessCatalogMutation(ctx, project.UID)
			cfg.Publish().Event(project.ID, *evt)
		}
		out := &api.RestoreProjectResponse{}
		out.Body.Project = httpd.DbProjectToOut(project)
		out.Body.Event = evt
		out.Body.Changed = changed
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "detachProjectAlias",
		Method:      "DELETE",
		Path:        "/api/v1/projects/{project_id}/aliases/{alias_id}",
	}, func(ctx context.Context, in *api.DetachProjectAliasRequest) (*api.DetachProjectAliasResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Actor)
		if err != nil {
			return nil, err
		}
		// (project_id, alias_id) is validated atomically inside the delete
		// transaction so a reassignment between any preflight and the delete
		// cannot drop an alias from a different project than the request named.
		alias, evt, err := cfg.DB.DetachProjectAlias(ctx, db.DetachAliasParams{
			ProjectID: in.ProjectID, AliasID: in.AliasID, Actor: actor, Force: in.Force,
		})
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "alias_not_found",
				"alias not found for the requested project", "", nil)
		case errors.Is(err, db.ErrAliasIsLast):
			return nil, api.NewError(409, "alias_is_last",
				"alias is the only one for its project",
				"pass --force to drop it anyway, or attach a replacement alias first", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Event(alias.ProjectID, *evt)
		out := &api.DetachProjectAliasResponse{}
		out.Body.Alias = alias
		out.Body.Event = evt
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "attachProjectAlias",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/aliases",
	}, func(ctx context.Context, in *api.AttachProjectAliasRequest) (*api.AttachProjectAliasResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		info := config.AliasInfo{Identity: in.Body.Identity, Kind: in.Body.Kind}
		if err := config.ValidateAliasInfo(info); err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		params := db.AttachProjectAliasParams{ProjectID: project.ID, Identity: info.Identity, Kind: info.Kind, Actor: actor}
		alias, events, changed, err := cfg.DB.AttachProjectAlias(ctx, params)
		if errors.Is(err, db.ErrAliasExists) {
			alias, events, changed, err = attachExistingProjectAlias(ctx, cfg.DB, params, in.Body.Reassign)
		}
		switch {
		case errors.Is(err, db.ErrNotFound):
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		case errors.Is(err, db.ErrAliasExists):
			return nil, api.NewError(409, "project_alias_conflict",
				"alias changed while attaching", "retry the command",
				map[string]any{"alias_identity": info.Identity})
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		for i := range events {
			httpd.DeliverProjectMutation(cfg, &events[i])
		}
		out := &api.AttachProjectAliasResponse{}
		out.Body.Project = httpd.DbProjectToOut(project)
		out.Body.Alias = alias
		out.Body.Changed = changed
		out.Body.Events = append([]db.Event{}, events...)
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "renameProject",
		Method:      "PATCH",
		Path:        "/api/v1/projects/{project_id}",
	}, func(ctx context.Context, in *api.RenameProjectRequest) (*api.ShowProjectResponse, error) {
		actor, err := ProjectMutationActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSpace(in.Body.Name)
		if err := config.ValidateProjectName(name); err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		p, event, _, err := cfg.DB.RenameProjectAndEvent(ctx, in.ProjectID, name, actor)
		if errors.Is(err, db.ErrProjectNameExists) {
			return nil, projectNameExistsError(ctx, cfg.DB, name)
		}
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if event != nil {
			httpd.DeliverProjectMutation(cfg, event)
		}
		aliases, err := cfg.DB.ProjectAliases(ctx, p.ID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.ShowProjectResponse{}
		out.Body.Project = httpd.DbProjectToOut(p)
		out.Body.Aliases = aliases
		return out, nil
	})
}

func ensureWebLocalProjectInitAllowed(ctx context.Context, in *api.InitProjectRequest) error {
	principal, ok := httpd.PrincipalFromContext(ctx)
	if !ok || principal.Kind != httpd.PrincipalWebLocal {
		return nil
	}
	if in.Body.Alias != nil || in.Body.Replace || in.Body.Reassign {
		return api.NewError(http.StatusForbidden, "web_local_operation_forbidden", "local web sessions cannot use aliases, replace, or reassign", "", nil)
	}
	if in.Body.StartPath != "" && !filepath.IsAbs(in.Body.StartPath) {
		return api.NewError(http.StatusBadRequest, "validation", "start_path must be absolute", "", nil)
	}
	return nil
}

func checkWebLocalServerConfig(ctx context.Context, start string, disc config.DiscoveredPaths) error {
	resolved, err := pathresolve.EvalSymlinks(start)
	if err != nil {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	var roots []string
	paths := []string{start, resolved}
	if disc.WorkspaceRoot != "" || disc.GitRoot != "" {
		paths = append(paths, config.WriteDestination(disc, start))
	}
	for _, path := range paths {
		root, _, ok, err := config.FindLocalConfig(ctx, path)
		if err != nil {
			return projectConfigReadError(config.LocalConfigFilename, err)
		}
		if ok {
			roots = append(roots, root)
		}
	}
	if disc.WorkspaceRoot == "" && disc.GitRoot == "" {
		roots = append(roots, config.WriteDestination(disc, start))
	}
	for _, root := range roots {
		local, err := config.ReadLocalConfigNoFollow(root)
		if errors.Is(err, config.ErrLocalConfigMissing) {
			continue
		}
		if errors.Is(err, fslink.ErrIsLink) {
			return api.NewError(http.StatusConflict, "local_config_server_conflict", ".kata.local.toml cannot be a symbolic link", "", nil)
		}
		if err != nil {
			return projectConfigReadError(config.LocalConfigFilename, err)
		}
		if local.Server.URL != "" || local.Server.Daemon != "" {
			return api.NewError(http.StatusConflict, "local_config_server_conflict", "This repository is configured to use another server. Change or remove its .kata.local.toml before linking.", "", nil)
		}
	}
	return CheckWebLocalActiveDaemon()
}

func projectConfigReadError(filename string, err error) error {
	slog.Error("read project configuration", "error", err)
	return api.NewError(http.StatusBadRequest, "validation", "Cannot read or parse "+filename, "", nil)
}

func projectDiscoveryError(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && filepath.Base(pathErr.Path) == config.ProjectConfigFilename {
		return projectConfigReadError(config.ProjectConfigFilename, err)
	}
	return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
}

// CheckWebLocalActiveDaemon refuses to link a folder while another daemon is
// the active one.
func CheckWebLocalActiveDaemon() error {
	catalog, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return projectConfigReadError("config.toml", err)
	}
	if catalog.ActiveDaemon != "" {
		active, ok := catalog.ActiveCatalogDaemon()
		if !ok || !active.Local || active.Home != "" {
			return api.NewError(http.StatusConflict, "local_config_server_conflict", "Change the active daemon to the local daemon before linking.", "", nil)
		}
	}
	return nil
}

// WebProjectInitFieldsAllowed reports whether in uses only the fields that the
// web UI may set.
func WebProjectInitFieldsAllowed(in *api.InitProjectRequest) bool {
	return in.Body.StartPath == "" && !in.Body.Replace && !in.Body.Reassign && in.Body.Alias == nil
}

// ProjectInitMutation is a committed project change that is not published yet.
type ProjectInitMutation struct {
	Event       *db.Event
	ResetID     int64
	ProjectID   int64
	writeConfig projectConfigWrite
}

type projectConfigWrite func() error

func deliverProjectInitMutation(cfg httpd.Config, mutation ProjectInitMutation) {
	if mutation.ResetID != 0 {
		cfg.Publish().Reset(mutation.ProjectID, mutation.ResetID)
		return
	}
	if mutation.Event != nil {
		httpd.DeliverProjectMutation(cfg, mutation.Event)
	}
}

// FinishProjectInit publishes the events of a project that InitProject
// created, then writes its .kata.toml. It publishes even when initErr is set,
// because the store already committed.
func FinishProjectInit(
	cfg httpd.Config, mutation ProjectInitMutation, initErr error,
) error {
	deliverProjectInitMutation(cfg, mutation)
	if initErr != nil {
		return initErr
	}
	if mutation.writeConfig == nil {
		return nil
	}
	if err := mutation.writeConfig(); err != nil {
		return httpd.InternalAPIError(err)
	}
	return nil
}

// ProjectMutationActor returns the actor to record for a project change.
func ProjectMutationActor(ctx context.Context, actor string) (string, error) {
	return httpd.AttributedActor(ctx, actor)
}

func resolveProjectRequestCanMutate(in *api.ResolveProjectRequest) bool {
	return in.Body.Alias != nil || strings.TrimSpace(in.Body.StartPath) != ""
}

func errNoWorkspace() error {
	return api.NewError(404, "project_not_initialized",
		"no .kata.toml ancestor and no git ancestor",
		`run "kata init --project <name>" in the workspace root, or pass --project <name>`, nil)
}

// resolveProject implements project resolution. Inputs are tried in
// priority order: alias (path-free, with optional name fallback +
// first-seen attach when allowAttach is true), then bare name (strict
// path-free lookup), then start_path (legacy local-daemon walk). When
// allowAttach is false (read-only tokens), resolution never attaches an
// alias or repairs .kata.toml. Resolve never creates projects: alias misses
// without a name match return 404.
func resolveProject(ctx context.Context, store db.Storage, alias *api.AliasInput, name, startPath string, allowAttach bool) (*api.ProjectResolveBody, error) {
	if alias != nil {
		return resolveByAliasInput(ctx, store, alias, name, allowAttach)
	}
	if name != "" {
		return resolveByName(ctx, store, name)
	}
	startPath = strings.TrimSpace(startPath)
	if startPath == "" {
		return nil, api.NewError(400, "validation",
			"one of alias, name, or start_path is required", "", nil)
	}
	abs, err := filepath.Abs(startPath)
	if err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	disc, err := config.DiscoverPaths(abs)
	if err != nil {
		return nil, projectDiscoveryError(err)
	}

	if body, ok, err := resolveByKataToml(ctx, store, disc, allowAttach); err != nil {
		return nil, err
	} else if ok {
		return body, nil
	}

	if disc.GitRoot != "" {
		return resolveByAlias(ctx, store, disc)
	}

	return nil, errNoWorkspace()
}

// resolveByAliasInput handles the alias-aware path-free resolve flow.
// The daemon never touches the client filesystem: alias.identity is the
// canonical key. When the alias is unknown but a name is supplied, the
// daemon falls back to name lookup and attaches the alias on first-seen
// so a remote client
// resolving against a daemon that was previously only reachable from a
// different host upgrades to the alias-first path on the next call.
// Resolve never creates projects: an unknown alias with an unknown (or
// absent) name returns 404.
func resolveByAliasInput(ctx context.Context, store db.Storage, in *api.AliasInput, name string, attachFirstSeen bool) (*api.ProjectResolveBody, error) {
	info := config.AliasInfo{
		Identity: in.Identity,
		Kind:     in.Kind,
	}
	if err := config.ValidateAliasInfo(info); err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	alias, err := store.AliasByIdentity(ctx, info.Identity)
	switch {
	case err == nil:
		project, err := store.ProjectByID(ctx, alias.ProjectID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if project.DeletedAt != nil {
			return nil, api.NewError(404, "project_not_initialized",
				"alias "+info.Identity+" points at an archived project",
				`run "kata init" to bind this workspace to an active project`, map[string]any{"alias": info.Identity})
		}
		if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
			return nil, err
		}
		return &api.ProjectResolveBody{
			Project: httpd.DbProjectToOut(project),
			Alias:   alias,
		}, nil
	case !errors.Is(err, db.ErrNotFound):
		return nil, httpd.InternalAPIError(err)
	}

	// Alias unknown. Fall back to name lookup if supplied so a fresh
	// client (new host or fresh checkout) can still resolve when the
	// project was registered without this alias.
	name = strings.TrimSpace(name)
	if name == "" {
		initName, err := derivedInitName(ctx, store, info, gitNameCandidates(info))
		if err != nil {
			return nil, err
		}
		data := map[string]any{"alias": info.Identity}
		if initName != "" {
			data["project"] = initName
		}
		return nil, projectNotInitialized(ctx, store, "alias "+info.Identity+" is not registered", initName, `run "kata init"`, data)
	}
	if err := config.ValidateProjectName(name); err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	project, err := store.ProjectByName(ctx, name)
	if errors.Is(err, db.ErrNotFound) {
		return nil, projectNotInitialized(ctx, store, "project "+name+" is not registered", name, fmt.Sprintf(`run "kata init" with --project set to %q`, name), map[string]any{"project": name})
	}
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, err
	}
	if !attachFirstSeen {
		return &api.ProjectResolveBody{Project: httpd.DbProjectToOut(project)}, nil
	}
	// First-seen attach: bind the supplied alias to the matched project
	// so subsequent resolves hit the alias path. Reassign=false matches
	// resolve's strict-lookup contract; an existing alias bound
	// elsewhere surfaces as 409 rather than silently moving.
	attached, err := attachAlias(ctx, store, project.ID, info, false)
	if err != nil {
		return nil, err
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, err
	}
	return &api.ProjectResolveBody{
		Project: httpd.DbProjectToOut(project),
		Alias:   attached,
	}, nil
}

// boundProjectName is the name of the live project identity is attached to,
// or "" when there is none.
func boundProjectName(ctx context.Context, store db.Storage, identity string) (string, error) {
	alias, err := store.AliasByIdentity(ctx, identity)
	if errors.Is(err, db.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", httpd.InternalAPIError(err)
	}
	project, err := store.ProjectByID(ctx, alias.ProjectID)
	if err != nil {
		return "", httpd.InternalAPIError(err)
	}
	if project.DeletedAt != nil {
		return "", nil
	}
	return project.Name, nil
}

// gitNameCandidates lists project names for a git remote, shortest first:
// the repository ("api"), the path without the host ("work-co-api"), then the
// whole remote ("github.com-work-co-api"). Other aliases get none.
func gitNameCandidates(info config.AliasInfo) []string {
	if info.Kind != "git" {
		return nil
	}
	parts := strings.Split(info.Identity, "/")
	candidates := []string{config.PickName("", info.Identity)}
	if len(parts) > 2 {
		candidates = append(candidates, strings.Join(parts[1:], "-"))
	}
	if len(parts) > 1 {
		candidates = append(candidates, strings.Join(parts, "-"))
	}
	return candidates
}

// derivedInitName is the name init uses for an unattached alias when the
// caller named none: the first valid candidate no project holds, or whose
// live project has no alias yet.
// A git remote may take an archived project's name, so init reports that project for restore; a local path, which a removed project no longer records, skips it.
// It returns "" without candidates.
func derivedInitName(ctx context.Context, store db.Storage, info config.AliasInfo, candidates []string) (string, error) {
	available := func(name string) (bool, error) {
		project, err := store.ProjectByNameIncludingArchived(ctx, name)
		if errors.Is(err, db.ErrNotFound) {
			return true, nil
		}
		if err != nil {
			return false, httpd.InternalAPIError(err)
		}
		if project.DeletedAt != nil {
			return info.Kind == "git", nil
		}
		if httpd.AuthorizeIssueScopedProject(ctx, project) != nil {
			return false, nil // another caller's project holds the name
		}
		aliases, err := store.ProjectAliases(ctx, project.ID)
		if err != nil {
			return false, httpd.InternalAPIError(err)
		}
		return len(aliases) == 0, nil
	}
	for _, name := range candidates {
		if err := config.ValidateProjectName(name); err != nil {
			return "", api.NewError(400, "validation", err.Error(), "", nil)
		}
		if ok, err := available(name); ok || err != nil {
			return name, err
		}
	}
	if len(candidates) > 0 {
		return "", api.NewError(400, "validation",
			"every project name derived from "+info.Identity+" is taken",
			"pass --project to name the project", nil)
	}
	return "", nil
}

func projectNotInitialized(ctx context.Context, store db.Storage, message, name, initCommand string, data map[string]any) error {
	hint := initCommand + " in this workspace"
	if initCommand == "" {
		hint = "run kata projects create -- " + shellquote.Quote(name)
	}
	if name != "" {
		project, err := store.ProjectByNameIncludingArchived(ctx, name)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return httpd.InternalAPIError(err)
		}
		if err == nil && project.DeletedAt != nil && httpd.CanSeeProject(ctx, project) {
			hint = fmt.Sprintf(`run "kata projects restore id:%d"`, project.ID)
			if initCommand != "" {
				hint += fmt.Sprintf(`, then %s in this workspace`, initCommand)
			}
		} else if initCommand != "" {
			hint = fmt.Sprintf(`%s: it attaches this workspace to the active project %q, or creates it if none exists`, initCommand, name)
		}
	}
	return api.NewError(404, "project_not_initialized", message, hint, data)
}

func resolveByName(ctx context.Context, store db.Storage, name string) (*api.ProjectResolveBody, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, api.NewError(400, "validation", "name must be non-empty", "", nil)
	}
	if err := config.ValidateProjectName(name); err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	project, err := store.ProjectByName(ctx, name)
	if errors.Is(err, db.ErrNotFound) {
		return nil, projectNotInitialized(ctx, store, "project "+name+" is not registered", name, "", map[string]any{"project": name})
	}
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, err
	}
	return &api.ProjectResolveBody{Project: projectOutForCaller(ctx, project)}, nil
}

// resolveByKataToml returns (body, true, nil) when a .kata.toml binding
// exists at the workspace root and resolves to a project. Returns
// (nil, false, nil) when there is no .kata.toml. Surfaces parse errors.
// When allowAttach is false, it resolves by alias or recorded project name
// without repairing .kata.toml or attaching a local alias.
func resolveByKataToml(ctx context.Context, store db.Storage, disc config.DiscoveredPaths, allowAttach bool) (*api.ProjectResolveBody, bool, error) {
	if disc.WorkspaceRoot == "" {
		return nil, false, nil
	}
	cfgFile, err := config.ReadProjectConfig(disc.WorkspaceRoot)
	if err != nil {
		if errors.Is(err, config.ErrProjectConfigMissing) {
			return nil, false, nil
		}
		return nil, false, projectConfigReadError(config.ProjectConfigFilename, err)
	}
	if body, ok, err := resolveByAliasIfAvailable(ctx, store, disc); err != nil {
		return nil, false, err
	} else if ok {
		if body == nil {
			return nil, false, api.NewError(500, "internal", "alias resolver returned no project", "", nil)
		}
		if allowAttach && cfgFile.Project.Name != "" && body.Project.Name != cfgFile.Project.Name {
			if err := config.RepairProjectConfig(disc.WorkspaceRoot, body.Project.Name); err != nil {
				return nil, false, httpd.InternalAPIError(err)
			}
		}
		return body, true, nil
	}
	project, err := store.ProjectByName(ctx, cfgFile.Project.Name)
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, projectNotInitialized(ctx, store, "project "+cfgFile.Project.Name+" is bound by .kata.toml but not registered", cfgFile.Project.Name, `run "kata init"`, map[string]any{"project": cfgFile.Project.Name})
	}
	if err != nil {
		return nil, false, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, false, err
	}
	if !allowAttach {
		return &api.ProjectResolveBody{
			Project:       httpd.DbProjectToOut(project),
			WorkspaceRoot: disc.WorkspaceRoot,
		}, true, nil
	}
	alias, err := upsertAliasFor(ctx, store, project.ID, disc, false)
	if err != nil {
		return nil, false, err
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, false, err
	}
	return &api.ProjectResolveBody{
		Project:       httpd.DbProjectToOut(project),
		Alias:         alias,
		WorkspaceRoot: disc.WorkspaceRoot,
	}, true, nil
}

func resolveByAliasIfAvailable(ctx context.Context, store db.Storage, disc config.DiscoveredPaths) (*api.ProjectResolveBody, bool, error) {
	if disc.GitRoot == "" && disc.WorkspaceRoot == "" {
		return nil, false, nil
	}
	info, err := config.ComputeAliasIdentity(ctx, disc)
	if err != nil {
		return nil, false, api.NewError(400, "validation", err.Error(), "", nil)
	}
	alias, err := store.AliasByIdentity(ctx, info.Identity)
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, httpd.InternalAPIError(err)
	}
	project, err := store.ProjectByID(ctx, alias.ProjectID)
	if err != nil {
		return nil, false, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, false, err
	}
	return &api.ProjectResolveBody{
		Project:       httpd.DbProjectToOut(project),
		Alias:         alias,
		WorkspaceRoot: aliasWorkspaceRoot(disc),
	}, true, nil
}

// resolveByAlias looks up the alias derived from the git root and returns
// the bound project. Caller guarantees disc.GitRoot != "".
func resolveByAlias(ctx context.Context, store db.Storage, disc config.DiscoveredPaths) (*api.ProjectResolveBody, error) {
	info, err := config.ComputeAliasIdentity(ctx, disc)
	if err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	alias, err := store.AliasByIdentity(ctx, info.Identity)
	if errors.Is(err, db.ErrNotFound) {
		name, err := derivedInitName(ctx, store, info, gitNameCandidates(info))
		if err != nil {
			return nil, err
		}
		return nil, projectNotInitialized(ctx, store, "no kata project is attached to this workspace", name, `run "kata init"`, nil)
	}
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	project, err := store.ProjectByID(ctx, alias.ProjectID)
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return nil, err
	}
	return &api.ProjectResolveBody{
		Project:       httpd.DbProjectToOut(project),
		Alias:         alias,
		WorkspaceRoot: aliasWorkspaceRoot(disc),
	}, nil
}

func aliasWorkspaceRoot(disc config.DiscoveredPaths) string {
	if disc.GitRoot != "" {
		return disc.GitRoot
	}
	return disc.WorkspaceRoot
}

func checkWebProjectConfigLink(ctx context.Context, root string) error {
	principal, ok := httpd.PrincipalFromContext(ctx)
	if !ok || principal.Kind != httpd.PrincipalWebLocal {
		return nil
	}
	linked, err := fslink.IsLink(filepath.Join(root, config.ProjectConfigFilename))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return httpd.InternalAPIError(err)
	}
	if linked {
		return api.NewError(409, "project_binding_conflict", ".kata.toml cannot be a symbolic link", "", nil)
	}
	return nil
}

// InitProject creates or finds the project that req names. The caller must
// pass the result to FinishProjectInit.
func InitProject(
	ctx context.Context, store db.Storage, req *api.InitProjectRequest, actor string,
) (*api.ProjectResolveBody, ProjectInitMutation, bool, error) {
	if req.Body.StartPath == "" {
		if req.Body.Name == "" && req.Body.Alias == nil {
			return nil, ProjectInitMutation{}, false, api.NewError(400, "validation",
				"either name or start_path is required", "", nil)
		}
		return initByName(ctx, store, req, actor)
	}
	abs, err := filepath.Abs(req.Body.StartPath)
	if err != nil {
		return nil, ProjectInitMutation{}, false, api.NewError(400, "validation", err.Error(), "", nil)
	}
	disc, err := config.DiscoverPaths(abs)
	if err != nil {
		return nil, ProjectInitMutation{}, false, projectDiscoveryError(err)
	}
	if principal, ok := httpd.PrincipalFromContext(ctx); ok && principal.Kind == httpd.PrincipalWebLocal {
		if err := checkWebLocalServerConfig(ctx, abs, disc); err != nil {
			return nil, ProjectInitMutation{}, false, err
		}
	}
	if err := checkWebProjectConfigLink(ctx, config.WriteDestination(disc, abs)); err != nil {
		return nil, ProjectInitMutation{}, false, err
	}

	tomlCfg, err := readWorkspaceConfig(disc)
	if err != nil {
		return nil, ProjectInitMutation{}, false, err
	}

	name, err := pickInitName(ctx, req, disc, tomlCfg)
	if err != nil {
		return nil, ProjectInitMutation{}, false, err
	}

	// When --project was supplied outside any git/workspace ancestor, synthesize
	// a local alias rooted at the start path so upsertAliasFor has something to
	// attach. This is the explicit escape hatch documented in spec §2.4.
	if disc.GitRoot == "" && disc.WorkspaceRoot == "" {
		disc.WorkspaceRoot = abs
	}

	aliasInfo, err := config.ComputeAliasIdentity(ctx, disc)
	if err != nil {
		return nil, ProjectInitMutation{}, false, api.NewError(400, "validation", err.Error(), "", nil)
	}
	explicitName := strings.TrimSpace(req.Body.Name) != ""
	tomlName := tomlCfg != nil && strings.TrimSpace(tomlCfg.Project.Name) != ""
	principal, hasPrincipal := httpd.PrincipalFromContext(ctx)
	keepWorkspaceName := hasPrincipal && principal.Kind == httpd.PrincipalWebLocal && tomlName
	boundName, err := boundProjectName(ctx, store, aliasInfo.Identity)
	if err != nil {
		return nil, ProjectInitMutation{}, false, err
	}
	switch {
	case boundName != "":
		if !explicitName && !keepWorkspaceName {
			name = boundName
		}
	case !explicitName && !tomlName:
		candidates := gitNameCandidates(aliasInfo)
		if aliasInfo.Kind == "local" {
			candidates = config.LocalNameCandidates(aliasWorkspaceRoot(disc))
		}
		if name, err = derivedInitName(ctx, store, aliasInfo, candidates); err != nil {
			return nil, ProjectInitMutation{}, false, err
		}
	}
	// Preflight alias conflict before mutating anything: without this, a fresh
	// project row would be created and then orphaned when alias attach fails.
	if err := preflightAliasConflict(ctx, store, aliasInfo, name, req.Body.Reassign); err != nil {
		return nil, ProjectInitMutation{}, false, err
	}

	project, event, created, err := upsertProject(ctx, store, name, actor)
	if err != nil {
		return nil, ProjectInitMutation{}, false, err
	}
	mutation := ProjectInitMutation{Event: event, ProjectID: project.ID}

	alias, err := attachAlias(ctx, store, project.ID, aliasInfo, req.Body.Reassign)
	if err != nil {
		// Concurrent init can race past the preflight: a parallel request can
		// insert the alias between our preflight check and our attach. The
		// preflight catches the no-race case; here we clean up the orphan
		// project row so retries observe consistent state regardless of which
		// failure we hit.
		if created {
			if resetID, cleanupErr := store.HardDeleteProject(ctx, project.ID); cleanupErr == nil {
				mutation.Event = nil
				mutation.ResetID = resetID
			}
		}
		return nil, mutation, false, err
	}

	dest := config.WriteDestination(disc, abs)
	if tomlCfg == nil || tomlCfg.Project.Name != project.Name {
		mutation.writeConfig = func() error {
			if tomlCfg != nil && (!hasPrincipal || principal.Kind != httpd.PrincipalWebLocal) {
				return config.RepairProjectConfig(dest, project.Name)
			}
			return config.WriteProjectConfig(dest, project.Name)
		}
	}

	return &api.ProjectResolveBody{
		Project:       httpd.DbProjectToOut(project),
		Alias:         alias,
		WorkspaceRoot: dest,
	}, mutation, created, nil
}

func initByName(
	ctx context.Context, store db.Storage, req *api.InitProjectRequest, actor string,
) (*api.ProjectResolveBody, ProjectInitMutation, bool, error) {
	name := strings.TrimSpace(req.Body.Name)
	if req.Body.Reassign && req.Body.Alias == nil {
		return nil, ProjectInitMutation{}, false, api.NewError(400, "validation",
			"reassign requires alias metadata in path-free init",
			"omit --reassign or run from a workspace where the client can derive an alias", nil)
	}

	var aliasInfo *config.AliasInfo
	if req.Body.Alias != nil {
		info := config.AliasInfo{
			Identity: req.Body.Alias.Identity,
			Kind:     req.Body.Alias.Kind,
		}
		// ValidateAliasInfo applies kind-aware rules: git aliases get
		// the project-identity charset check; local aliases are
		// already normalized local:// identities and can contain
		// filesystem path characters.
		if err := config.ValidateAliasInfo(info); err != nil {
			return nil, ProjectInitMutation{}, false, api.NewError(400, "validation", err.Error(), "", nil)
		}
		aliasInfo = &info
	}
	if name == "" && aliasInfo != nil {
		var err error
		if name, err = boundProjectName(ctx, store, aliasInfo.Identity); err != nil {
			return nil, ProjectInitMutation{}, false, err
		}
		if name == "" {
			candidates := gitNameCandidates(*aliasInfo)
			if aliasInfo.Kind == "local" {
				candidates = req.Body.NameCandidates
			}
			if name, err = derivedInitName(ctx, store, *aliasInfo, candidates); err != nil {
				return nil, ProjectInitMutation{}, false, err
			}
		}
	}
	if err := config.ValidateProjectName(name); err != nil {
		return nil, ProjectInitMutation{}, false, api.NewError(400, "validation", err.Error(), "", nil)
	}
	if aliasInfo != nil {
		// Preflight before any project mutation, mirroring path-based
		// init: avoids creating an orphan project row when the alias
		// would conflict.
		if err := preflightAliasConflict(ctx, store, *aliasInfo, name, req.Body.Reassign); err != nil {
			return nil, ProjectInitMutation{}, false, err
		}
	}

	project, event, created, err := upsertProject(ctx, store, name, actor)
	if err != nil {
		return nil, ProjectInitMutation{}, false, err
	}
	mutation := ProjectInitMutation{Event: event, ProjectID: project.ID}

	body := &api.ProjectResolveBody{Project: httpd.DbProjectToOut(project)}
	if aliasInfo != nil {
		alias, err := attachAlias(ctx, store, project.ID, *aliasInfo, req.Body.Reassign)
		if err != nil {
			// Concurrent init can race past the preflight (alias
			// inserted between our check and our attach). Clean up
			// the orphan project row so retries observe consistent
			// state, matching the path-based recovery.
			if created {
				if resetID, cleanupErr := store.HardDeleteProject(ctx, project.ID); cleanupErr == nil {
					mutation.Event = nil
					mutation.ResetID = resetID
				}
			}
			return nil, mutation, false, err
		}
		body.Alias = alias
	}
	return body, mutation, created, nil
}

// readWorkspaceConfig reads .kata.toml only when a workspace root was actually
// discovered; passing "" to ReadProjectConfig would resolve to the daemon's
// cwd. Parse errors surface as 400; "missing" returns nil.
func readWorkspaceConfig(disc config.DiscoveredPaths) (*config.ProjectConfig, error) {
	if disc.WorkspaceRoot == "" {
		return nil, nil
	}
	cfgFile, err := config.ReadProjectConfig(disc.WorkspaceRoot)
	if err != nil {
		if errors.Is(err, config.ErrProjectConfigMissing) {
			return nil, nil
		}
		return nil, projectConfigReadError(config.ProjectConfigFilename, err)
	}
	return cfgFile, nil
}

func pickInitName(ctx context.Context, req *api.InitProjectRequest, disc config.DiscoveredPaths, tomlCfg *config.ProjectConfig) (string, error) {
	choice, err := config.PickInitName(ctx, disc, tomlCfg, req.Body.Name, req.Body.Replace)
	switch {
	case errors.Is(err, config.ErrNameConflict):
		hint := "pass replace=true to overwrite"
		if principal, ok := httpd.PrincipalFromContext(ctx); ok && principal.Kind == httpd.PrincipalWebLocal {
			hint = ""
		}
		return "", api.NewError(http.StatusConflict, "project_binding_conflict", err.Error(), hint, nil)
	case errors.Is(err, config.ErrNoNameSource):
		return "", api.NewError(400, "validation",
			err.Error(), `pass name or run inside a workspace`, nil)
	case err != nil:
		return "", api.NewError(400, "validation", err.Error(), "", nil)
	}
	if err := config.ValidateProjectName(choice.Name); err != nil {
		return "", api.NewError(400, "validation", err.Error(), "", nil)
	}
	return choice.Name, nil
}

func upsertProject(ctx context.Context, store db.Storage, name, actor string) (db.Project, *db.Event, bool, error) {
	got, err := store.ProjectByName(ctx, name)
	if err == nil {
		if err := httpd.AuthorizeIssueScopedProject(ctx, got); err != nil {
			return db.Project{}, nil, false, err
		}
		return got, nil, false, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.Project{}, nil, false, httpd.InternalAPIError(err)
	}
	if archived, archErr := store.ProjectByNameIncludingArchived(ctx, name); archErr == nil && archived.DeletedAt != nil {
		if err := httpd.AuthorizeIssueScopedProject(ctx, archived); err != nil {
			return db.Project{}, nil, false, err
		}
		return db.Project{}, nil, false, api.NewError(409, "project_archived",
			"project with this name was archived via `kata projects remove`",
			fmt.Sprintf("run `kata projects restore id:%d` or pick a different name", archived.ID),
			map[string]any{"name": name, "deleted_at": archived.DeletedAt})
	}
	created, event, err := store.CreateProjectAndEvent(ctx, name, actor)
	if err != nil {
		return db.Project{}, nil, false, httpd.InternalAPIError(err)
	}
	httpd.RecordProjectAccessCatalogMutation(ctx, created.UID)
	return created, &event, true, nil
}

// upsertAliasFor is the disc-flavored entry point used during resolve, where
// no preflight has happened. It computes the alias identity then delegates.
func upsertAliasFor(ctx context.Context, store db.Storage, projectID int64, disc config.DiscoveredPaths, reassign bool) (db.ProjectAlias, error) {
	info, err := config.ComputeAliasIdentity(ctx, disc)
	if err != nil {
		return db.ProjectAlias{}, api.NewError(400, "validation", err.Error(), "", nil)
	}
	return attachAlias(ctx, store, projectID, info, reassign)
}

// attachAlias attaches a pre-computed alias identity to projectID. If the
// alias is already attached to a *different* project, returns
// project_alias_conflict (409) unless reassign is true (in which case we move
// it). When called after preflightAliasConflict, the conflict branch is
// unreachable but kept for callers that haven't preflit.
func attachAlias(ctx context.Context, store db.Storage, projectID int64, info config.AliasInfo, reassign bool) (db.ProjectAlias, error) {
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil {
		return db.ProjectAlias{}, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, project); err != nil {
		return db.ProjectAlias{}, err
	}
	existing, err := store.AliasByIdentity(ctx, info.Identity)
	if err == nil {
		return applyExistingAlias(ctx, store, projectID, info, existing, reassign)
	}
	if !errors.Is(err, db.ErrNotFound) {
		return db.ProjectAlias{}, httpd.InternalAPIError(err)
	}
	a, err := store.AttachAlias(ctx, projectID, info.Identity, info.Kind)
	if err != nil {
		// A UNIQUE constraint failure on alias_identity means a concurrent init
		// beat us to the insert. Refetch the now-existing alias and apply the
		// same existing-alias logic: idempotent if it points to this project,
		// conflict or reassign otherwise.
		if errors.Is(err, db.ErrAliasExists) {
			raced, refetchErr := store.AliasByIdentity(ctx, info.Identity)
			if refetchErr != nil {
				return db.ProjectAlias{}, api.NewError(500, "internal",
					"alias UNIQUE conflict but refetch failed: "+refetchErr.Error(), "", nil)
			}
			return applyExistingAlias(ctx, store, projectID, info, raced, reassign)
		}
		return db.ProjectAlias{}, httpd.InternalAPIError(err)
	}
	return a, nil
}

// applyExistingAlias handles the case where an alias row already exists.
// If the alias belongs to projectID it is returned, enabling idempotent
// concurrent inits. Otherwise the alias is either moved (reassign=true) or a
// 409 is returned.
func applyExistingAlias(ctx context.Context, store db.Storage, projectID int64, info config.AliasInfo, existing db.ProjectAlias, reassign bool) (db.ProjectAlias, error) {
	source, err := store.ProjectByID(ctx, existing.ProjectID)
	if err != nil {
		return db.ProjectAlias{}, httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, source); err != nil {
		return db.ProjectAlias{}, err
	}
	if existing.ProjectID == projectID {
		return existing, nil
	}
	if !reassign {
		return db.ProjectAlias{}, api.NewError(http.StatusConflict, "project_alias_conflict",
			"alias already attached to a different project",
			"pass --reassign to move it", map[string]any{
				"alias_identity":      info.Identity,
				"existing_project_id": existing.ProjectID,
			})
	}
	if execErr := store.ReassignAlias(ctx, existing.ID, projectID); execErr != nil {
		return db.ProjectAlias{}, httpd.InternalAPIError(execErr)
	}
	refreshed, _ := store.AliasByIdentity(ctx, info.Identity)
	return refreshed, nil
}

// attachExistingProjectAlias handles an alias the store refused to attach
// because another project holds it. The caller must be allowed to see that
// project before the refusal names it or the alias moves off it.
func attachExistingProjectAlias(ctx context.Context, store db.Storage, params db.AttachProjectAliasParams, reassign bool) (db.ProjectAlias, []db.Event, bool, error) {
	fail := func(err error) (db.ProjectAlias, []db.Event, bool, error) {
		return db.ProjectAlias{}, nil, false, err
	}
	existing, err := store.AliasByIdentity(ctx, params.Identity)
	if errors.Is(err, db.ErrNotFound) {
		// Detached since the refusal: the caller retries.
		return fail(db.ErrAliasExists)
	}
	if err != nil {
		return fail(httpd.InternalAPIError(err))
	}
	source, err := store.ProjectByID(ctx, existing.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		// Merged away since: the alias moved with it.
		return fail(db.ErrAliasExists)
	}
	if err != nil {
		return fail(httpd.InternalAPIError(err))
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, source); err != nil {
		return fail(err)
	}
	ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{source.ID}, nil, false)
	if err != nil {
		return fail(err)
	}
	// A concurrent attach may already have put the alias on the target.
	if source.ID != params.ProjectID && !reassign {
		return fail(api.NewError(http.StatusConflict, "project_alias_conflict",
			"alias already attached to project "+source.Name,
			"pass --reassign to move it", map[string]any{
				"alias_identity":        params.Identity,
				"existing_project_id":   source.ID,
				"existing_project_name": source.Name,
			}))
	}
	params.FromProjectID = source.ID
	return store.AttachProjectAlias(ctx, params)
}

// preflightAliasConflict returns 409 project_alias_conflict when an existing
// alias is bound to a different project than targetName and reassign is
// false. Run before any project mutation so a doomed init does not leave an
// orphan project row.
func preflightAliasConflict(ctx context.Context, store db.Storage, info config.AliasInfo, targetName string, reassign bool) error {
	if reassign {
		return nil
	}
	existing, err := store.AliasByIdentity(ctx, info.Identity)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	existingProject, err := store.ProjectByID(ctx, existing.ProjectID)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if err := httpd.AuthorizeIssueScopedProject(ctx, existingProject); err != nil {
		return err
	}
	if existingProject.Name == targetName {
		return nil
	}
	targetProject, err := store.ProjectByName(ctx, targetName)
	if err == nil && targetProject.ID == existing.ProjectID {
		return nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return httpd.InternalAPIError(err)
	}
	return api.NewError(http.StatusConflict, "project_alias_conflict",
		"alias already attached to a different project",
		"pass --reassign to move it", map[string]any{
			"alias_identity":      info.Identity,
			"existing_project_id": existing.ProjectID,
		})
}
