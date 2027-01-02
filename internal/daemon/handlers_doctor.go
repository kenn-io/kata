package daemon

import (
	"context"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/diagnostics"
)

func registerDoctorHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{OperationID: "doctor", Method: "GET", Path: httpd.PathDoctor}, func(ctx context.Context, _ *struct{}) (*api.DoctorResponse, error) {
		ownerLocal := httpd.OwnerLocalTransport(ctx)
		if httpd.WebSessionAuthenticated(ctx) ||
			((httpd.InsecureReadonlyRequest(ctx) || (cfg.InsecureReadonly && cfg.Auth.Token == "")) && !ownerLocal) ||
			(httpd.UnauthenticatedPrivateNetworkRequest(ctx) && !ownerLocal) {
			return nil, api.NewError(403, "doctor_forbidden", "operator diagnostics require local owner or administrator authority", "", nil)
		}
		p, ok := httpd.PrincipalFromContext(ctx)
		// A mounted host has already authorized this exact manage operation.
		if !ok || p.Kind != httpd.PrincipalHost {
			if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
				return nil, err
			}
		}
		out := &api.DoctorResponse{}
		out.Body.AgentsView = &api.DoctorAgentsView{State: "off"}
		if cfg.AgentsView != nil {
			out.Body.AgentsView.State, out.Body.AgentsView.APIVersion = cfg.AgentsView.Probe(ctx)
		}
		out.Body.Hooks.Hooks = []diagnostics.Hook{}
		if source, ok := cfg.Hooks.(interface{ Diagnostics() diagnostics.Hooks }); ok {
			out.Body.Hooks = source.Diagnostics()
		}
		return out, nil
	})
}
