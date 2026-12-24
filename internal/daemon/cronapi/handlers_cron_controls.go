package cronapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// cronControls lists the controls this daemon can perform for the project.
// Job pause and resume forward from a replica to the hub. The rest are root
// policy, so a replica does not offer them.
func cronControls(ctx context.Context, cfg httpd.Config, projectID int64) ([]string, error) {
	controls := []string{"job_pause"}
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	if err == nil && binding.Role != db.FederationRoleHub {
		return controls, nil
	}
	return append(controls, "project_pause", "run_request", "cancel_request", "resume_discard_missed"), nil
}

func registerCronControlHandlers(h huma.API, cfg httpd.Config) {
	for _, action := range []struct {
		name, method string
		paused       bool
	}{
		{"pause", http.MethodPut, true}, {"resume", http.MethodDelete, false},
	} {
		huma.Register(h, huma.Operation{OperationID: action.name + "CronProject", Method: action.method, Path: "/api/v1/projects/{project_id}/cron/pause"}, func(ctx context.Context, in *api.CronProjectPauseRequest) (*api.CronProjectPauseResponse, error) {
			body := cmp.Or(in.Body, &api.CronProjectPauseBody{})
			ctx, actor, err := cronWriteContext(ctx, body.Actor)
			if err != nil {
				return nil, err
			}
			if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
			revision, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
			if err != nil {
				return nil, err
			}
			result, err := cfg.DB.SetCronProjectPause(ctx, db.SetCronProjectPauseIn{ProjectID: in.ProjectID, Actor: actor, Reason: body.Reason, Paused: action.paused, DiscardMissed: in.DiscardMissed, ExpectedRevision: revision})
			if err != nil {
				if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
					return nil, api.NewError(409, "revision_conflict", fmt.Sprintf("project revision is %d", conflict.CurrentRevision), "Read the project and retry deliberately.", nil)
				}
				if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
					return nil, api.NewError(409, "federated_read_only", "project cron policy belongs to the owning hub", "Run the same command against the project's owning hub, for example with --daemon <hub-name>.", nil)
				}
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", true)
			}
			if result.Changed {
				cfg.Publish().Event(in.ProjectID, result.Event)
			}
			out := &api.CronProjectPauseResponse{}
			out.Body.ProjectPause = api.CronProjectPauseFromMetadata(result.Project.Metadata)
			out.Body.Changed = result.Changed
			return out, nil
		})
	}
}
