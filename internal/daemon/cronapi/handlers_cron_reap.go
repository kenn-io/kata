package cronapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func registerCronReapHandler(h huma.API, cfg httpd.Config) {
	huma.Register(h, huma.Operation{OperationID: "reapCronRun", Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/cron/runs/{run_uid}/reap", MaxBodyBytes: 8192}, func(ctx context.Context, in *api.ReapCronRunRequest) (*api.ReapCronRunResponse, error) {
		ctx, actor, err := cronWriteContext(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		reapIn := db.ReapCronRun{ProjectID: in.ProjectID, UID: in.RunUID, Actor: actor, ExpectedRevision: in.Body.ExpectedRevision, Force: in.Body.Force, Now: httpd.DaemonObservationTime(cfg), Access: httpd.CronRequestAccess(ctx)}
		result, err := cfg.DB.ReapCronRun(ctx, reapIn)
		if admitErr, ok := errors.AsType[*db.CronRunAdmissionRequiredError](err); ok && !errors.Is(err, db.ErrTransactionFinalizationFailed) {
			var release func()
			if admitErr.Sessions {
				ctx, release, err = admitCronSessions(ctx, cfg, in.ProjectID, admitErr.SummaryV2)
			} else {
				ctx, release, err = admitCronSummary(ctx, cfg, in.ProjectID)
			}
			if err != nil {
				return nil, err
			}
			defer release()
			result, err = cfg.DB.ReapCronRun(ctx, reapIn)
			if admitErr.Sessions && !admitErr.SummaryV2 && errors.Is(err, db.ErrUnsupportedEventFeatures) {
				return nil, replica.FederationFeatureError(feddb.RequireEventFeatures("", feddb.CronRunSessionsEventFeature))
			}
		}
		if errors.Is(err, db.ErrCronRunNotRunning) {
			return nil, api.NewError(409, "cron_run_not_running", err.Error(), "refresh the run before retrying", nil)
		}
		if errors.Is(err, db.ErrCronRunUnevaluated) {
			return nil, api.NewError(409, "cron_run_unevaluated", err.Error(), "upgrade the daemon or explicitly force reap", nil)
		}
		if staleErr, ok := errors.AsType[*db.CronRunNotStaleError](err); ok {
			return nil, api.NewError(409, "cron_run_not_stale", err.Error(), "wait for the deadline or explicitly force reap", map[string]any{"stale_at": staleErr.StaleAt})
		}
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
		}
		cfg.Publish().Events(in.ProjectID, result.Events)
		out := &api.ReapCronRunResponse{}
		out.Body.Run, out.Body.Events = api.CronRunFrom(result.Run), result.Events
		return out, nil
	})
}
