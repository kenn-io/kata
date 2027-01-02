package cronapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/uid"
)

func registerCronRuntimeHandlers(h huma.API, cfg httpd.Config) {
	base := "/api/v1/projects/{project_id}/cron/runtimes"
	huma.Register(h, huma.Operation{OperationID: "beatCronRuntime", Method: http.MethodPut, Path: base + "/{runtime_uid}", MaxBodyBytes: cron.RuntimeBeatLimit}, func(ctx context.Context, in *api.BeatCronRuntimeRequest) (*api.BeatCronRuntimeResponse, error) {
		ctx, actor, err := cronWriteContext(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		if !uid.Valid(in.RuntimeUID) || strings.ToUpper(in.RuntimeUID) != in.RuntimeUID {
			return nil, api.NewError(400, "validation", "runtime identity must be a canonical uppercase ULID", "", nil)
		}
		runtime, err := cfg.CronRuntimes.Beat(in.ProjectID, in.RuntimeUID, actor, in.Body.RuntimeBeat)
		if errors.Is(err, httpd.ErrCronRuntimeLimit) {
			return nil, api.NewError(429, "cron_runtime_limit", err.Error(), "retry after retained runtime evidence expires", nil)
		}
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", true)
		}
		out := &api.BeatCronRuntimeResponse{}
		out.Body.Runtime = runtime
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronRuntimes", Method: http.MethodGet, Path: base}, func(ctx context.Context, in *api.CronProjectRequest) (*api.CronRuntimesResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		return &api.CronRuntimesResponse{Body: cfg.CronRuntimes.List(in.ProjectID)}, nil
	})
}
