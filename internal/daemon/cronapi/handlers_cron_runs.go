package cronapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func cronRunAPIError(ctx context.Context, cfg httpd.Config, err error, projectID int64, id string) error {
	if errors.Is(err, db.ErrUnsupportedEventFeatures) {
		return cronSummaryUnsupported()
	}
	if errors.Is(err, db.ErrCronConflict) {
		data := map[string]any{}
		if current, readErr := cfg.DB.CronRun(ctx, projectID, id); readErr == nil {
			data["current"] = api.CronRunFrom(current)
		}
		return api.NewError(409, "cron_conflict", err.Error(), "refresh the run observation before retrying", data)
	}
	return cronAPIError(ctx, cfg, err, projectID, "", true)
}
func registerCronRunHandlers(h huma.API, cfg httpd.Config) {
	registerCronReapHandler(h, cfg)
	registerCronRunPruneHandler(h, cfg)
	registerCronFleetHandlers(h, cfg)
	base := "/api/v1/projects/{project_id}/cron"
	huma.Register(h, huma.Operation{OperationID: "getCronCapabilities", Method: http.MethodGet, Path: base + "/capabilities"}, func(ctx context.Context, in *api.CronProjectRequest) (*api.CronCapabilitiesResponse, error) {
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		out := &api.CronCapabilitiesResponse{EventFeatures: feddb.SupportedEventFeatures}
		out.Body.ProjectUID = project.UID
		out.Body.ProjectRevision = project.Revision
		out.Body.EventFeatures = []string{feddb.CronRunSummaryV2Feature, db.CronEventFeature, feddb.CronRunSkippedEventFeature, feddb.CronRunSessionsEventFeature, feddb.CronWorkflowArgvEventFeature}
		out.Body.Usage = &api.CronUsageSource{Source: "none"}
		if cfg.AgentsView != nil && cfg.AgentsView.Enabled() {
			out.Body.Usage.Source = "agentsview"
		}
		execution, err := cronExecutionPolicy(ctx, cfg, project)
		if err != nil {
			return nil, err
		}
		out.Body.Execution = &execution
		if out.Body.Access, err = httpd.EffectiveCronAccess(ctx, cfg, project); err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out.Body.ProjectPause = api.CronProjectPauseFromMetadata(project.Metadata)
		if out.Body.Controls, err = cronControls(ctx, cfg, in.ProjectID); err != nil {
			return nil, err
		}
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "getCronRunUsage", Method: http.MethodGet, Path: base + "/runs/{run_uid}/usage", Middlewares: huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
		ctx.SetHeader("Cache-Control", api.CronUsageCacheControl)
		next(ctx)
	}}}, func(ctx context.Context, in *api.CronRunRequest) (*api.CronUsageResponse, error) {
		if httpd.InsecureReadonlyRequest(ctx) {
			return nil, api.NewError(403, "usage_forbidden", "anonymous clients cannot request usage", "", nil)
		}
		if cfg.AgentsView == nil || !cfg.AgentsView.Enabled() {
			return nil, api.NewError(503, "usage_source_disabled", "usage source is disabled", "", nil)
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		run, err := cfg.DB.CronRun(ctx, in.ProjectID, in.RunUID)
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
		}
		usage, err := cfg.AgentsView.Usage(ctx, run.UID, run.Summary)
		if errors.Is(err, agentsview.ErrTotalOverflow) {
			return nil, api.NewError(502, "usage_total_overflow", "usage total cannot be represented", "", nil)
		}
		if err != nil {
			return nil, api.NewError(503, "usage_source_disabled", "usage source is disabled", "", nil)
		}
		return &api.CronUsageResponse{Body: usage}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "observeCronRun", Method: http.MethodPut, Path: base + "/runs/{run_uid}", MaxBodyBytes: db.CronObservationLimit}, func(ctx context.Context, in *api.ObserveCronRunRequest) (*api.ObserveCronRunResponse, error) {
		ctx, actor, err := cronWriteContext(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		if err := checkCronExecution(ctx, cfg, project, in); err != nil {
			return nil, err
		}
		observation := in.Body.Native(in.ProjectID, in.RunUID, actor)
		observation.Access = httpd.CronRequestAccess(ctx)
		if in.Body.Summary.HasSessions() {
			replayCheck := observation
			replayCheck.ReplayOnly = true
			replayed, err := cfg.DB.ObserveCronRun(ctx, replayCheck)
			if err != nil {
				return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
			}
			if replayed.Replayed {
				out := &api.ObserveCronRunResponse{}
				out.Body.Run = api.CronRunFrom(replayed.Run)
				out.Body.Events = replayed.Events
				out.Body.Replayed = true
				return out, nil
			}
			var release func()
			ctx, release, err = admitCronSessions(ctx, cfg, in.ProjectID, in.Body.Summary.UsesV2())
			if err != nil {
				return nil, err
			}
			defer release()
		}
		result, err := cfg.DB.ObserveCronRun(ctx, observation)
		if !in.Body.Summary.HasSessions() && errors.Is(err, db.ErrCronSummaryAdmissionRequired) && !errors.Is(err, db.ErrTransactionFinalizationFailed) {
			var release func()
			ctx, release, err = admitCronSummary(ctx, cfg, in.ProjectID)
			if err != nil {
				return nil, err
			}
			defer release()
			result, err = cfg.DB.ObserveCronRun(ctx, observation)
		}
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
		}
		cfg.Publish().Events(in.ProjectID, result.Events)
		out := &api.ObserveCronRunResponse{}
		out.Body.Run = api.CronRunFrom(result.Run)
		out.Body.Events = result.Events
		out.Body.Replayed = result.Replayed
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "showCronRun", Method: http.MethodGet, Path: base + "/runs/{run_uid}"}, func(ctx context.Context, in *api.CronRunRequest) (*api.CronRunResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		run, err := cfg.DB.CronRun(ctx, in.ProjectID, in.RunUID)
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
		}
		out := &api.CronRunResponse{}
		runs, err := cronRunsWithStaleness(ctx, cfg, []db.CronRunView{run})
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, in.RunUID)
		}
		out.Body.Run = runs[0]
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "getCronRunStats", Method: http.MethodGet, Path: base + "/runs/stats"}, func(ctx context.Context, in *api.CronRunStatsRequest) (*api.CronRunStatsResponse, error) {
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		invalid := func(message string) error { return api.NewError(400, "validation", message, "", nil) }
		until := time.Now().UTC()
		if in.Until != "" {
			until, err = time.Parse(time.RFC3339, in.Until)
			if err != nil {
				return nil, invalid("invalid until")
			}
		}
		since := until.Add(-cron.RunStatsDefaultWindow)
		if in.Since != "" {
			since, err = time.Parse(time.RFC3339, in.Since)
			if err != nil {
				return nil, invalid("invalid since")
			}
		}
		if since.UTC().Year() < 0 || since.UTC().Year() > 9999 || until.UTC().Year() < 0 || until.UTC().Year() > 9999 {
			return nil, invalid("window endpoint outside RFC3339 UTC range")
		}
		if until.Sub(since) > cron.RunStatsMaxWindow {
			return nil, invalid("window must be at most 366 days")
		}
		if in.Bucket != "" && in.Bucket != "none" && in.Bucket != "day" {
			return nil, invalid("invalid bucket")
		}
		zone := in.Timezone
		if zone == "" {
			zone = "UTC"
		}
		loc, err := time.LoadLocation(zone)
		if err != nil || zone == "Local" {
			return nil, invalid("invalid timezone")
		}
		rows, truncated, err := cfg.DB.CronRunStats(ctx, db.CronRunStatsQuery{ProjectID: in.ProjectID, JobUID: in.JobUID, WorkflowUID: in.WorkflowUID, Since: since, Until: until})
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, "")
		}
		if truncated {
			since = rows[len(rows)-1].Executed()
		}
		out := &api.CronRunStatsResponse{}
		out.Body.ProjectUID, out.Body.JobUID, out.Body.WorkflowUID = project.UID, strings.ToUpper(in.JobUID), strings.ToUpper(in.WorkflowUID)
		out.Body.Window = api.CronRunStatsWindow{Since: since.UTC(), Until: until.UTC()}
		out.Body.Truncated = truncated
		out.Body.RunStatistics = cron.SummarizeRuns(rows, in.Bucket == "day", loc)
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronRuns", Method: http.MethodGet, Path: base + "/runs"}, func(ctx context.Context, in *api.CronRunsRequest) (*api.CronRunsResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		query, err := in.Native(in.ProjectID, nil)
		if err != nil {
			return nil, err
		}
		runs, err := cfg.DB.ListCronRuns(ctx, query)
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, "")
		}
		out := &api.CronRunsResponse{}
		filters := query.CronRunFilters
		out.Body.Filters = &filters
		out.Body.Runs, err = cronRunsWithStaleness(ctx, cfg, runs)
		if err != nil {
			return nil, cronRunAPIError(ctx, cfg, err, in.ProjectID, "")
		}
		if len(runs) == query.Limit {
			out.Body.NextBeforeUID = runs[len(runs)-1].UID
		}
		return out, nil
	})
}
