package daemon

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
)

// DaemonSettings reads and saves daemon configuration.
//
//nolint:revive // This service manages daemon-wide settings, not project settings.
type DaemonSettings interface {
	Status(context.Context) (api.DaemonSettings, error)
	Save(context.Context, api.DaemonSettingsInput) (api.DaemonSettings, error)
}

func registerDaemonSettingsHandlers(humaAPI huma.API, cfg ServerConfig) {
	authorize := func(ctx context.Context) error {
		if cfg.DaemonSettings == nil {
			return api.NewError(404, "not_found", "daemon settings are unavailable", "", nil)
		}
		if !localEmbeddingsAdministrator(ctx, cfg.InsecureReadonly, cfg.WebSessions) {
			return api.NewError(403, "forbidden", "daemon settings require daemon administration", "", nil)
		}
		return nil
	}
	huma.Register(humaAPI, huma.Operation{OperationID: "getDaemonSettings", Method: http.MethodGet, Path: "/api/v1/daemon/settings", Errors: []int{403, 404}}, func(ctx context.Context, _ *struct{}) (*struct{ Body api.DaemonSettings }, error) {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
		settings, err := cfg.DaemonSettings.Status(ctx)
		if err != nil {
			return nil, internalAPIError(err)
		}
		return &struct{ Body api.DaemonSettings }{Body: settings}, nil
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "saveDaemonSettings", Method: http.MethodPut, Path: "/api/v1/daemon/settings", Errors: []int{403, 404, 422}}, func(ctx context.Context, in *struct{ Body api.DaemonSettingsInput }) (*struct{ Body api.DaemonSettings }, error) {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
		settings, err := cfg.DaemonSettings.Save(ctx, in.Body)
		if err != nil {
			var validation *api.APIError
			if errors.As(err, &validation) && validation.Status == http.StatusUnprocessableEntity && validation.Code == "validation" {
				return nil, validation
			}
			return nil, internalAPIError(err)
		}
		if cfg.Broadcaster != nil && in.Body.Timezone != nil {
			cfg.Broadcaster.Broadcast(NewResetMsg(0, 0))
		}
		return &struct{ Body api.DaemonSettings }{Body: settings}, nil
	})
}
