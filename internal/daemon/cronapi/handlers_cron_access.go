package cronapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func registerCronAccessHandlers(h huma.API, cfg httpd.Config) {
	path := "/api/v1/projects/{project_id}/cron/access"
	huma.Register(h, huma.Operation{OperationID: "getCronAccess", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.CronProjectRequest) (*api.CronAccessResponse, error) {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if err != nil {
			return nil, httpd.ProjectAccessAPIError(err)
		}
		policy, err := cfg.DB.CronAccessPolicy(ctx, project.UID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.CronAccessResponse{}
		out.Body.Policy = policy
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "setCronAccess", Method: http.MethodPut, Path: path}, func(ctx context.Context, in *api.SetCronAccessRequest) (*api.CronAccessResponse, error) {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return nil, err
		}
		project, err := cfg.DB.ProjectByID(ctx, in.ProjectID)
		if err != nil {
			return nil, httpd.ProjectAccessAPIError(err)
		}
		policy, err := db.NormalizeCronAccessPolicy(db.ProjectCronAccessPolicy{ProjectUID: project.UID, Define: in.Body.Define, Observe: in.Body.Observe, Revision: in.Body.Revision})
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		policy, event, err := cfg.DB.SetCronAccessPolicy(ctx, policy, httpd.TokenAdminAuditActor(ctx, db.BootstrapActor))
		if errors.Is(err, db.ErrCronAccessRevisionConflict) {
			return nil, api.NewError(409, "revision_conflict", "cron access policy changed", "reload the current policy before editing", nil)
		}
		if errors.Is(err, db.ErrCronAccessTeamNotFound) {
			return nil, api.NewError(400, "invalid_team", "team does not exist", "", nil)
		}
		if err != nil {
			return nil, httpd.ProjectAccessAPIError(err)
		}
		cfg.Publish().Event(event.ProjectID, event)
		out := &api.CronAccessResponse{}
		out.Body.Policy = policy
		out.Body.Event = &event
		return out, nil
	})
}
