package httpd

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
)

var externalRootOperationIDs = map[string]bool{
	"listConnectors": true, "getConnectorStatus": true, "listConnectorFields": true,
	"mapConnectorField": true, "unmapConnectorField": true, "bindExternalRoot": true,
	"getExternalRootBridge": true, "reconcileExternalRootBridge": true,
	"reconcileExternalRootByKey": true, "pauseExternalRootBridge": true,
	"resumeExternalRootBridge": true, "resolveExternalField": true,
	"resolveExternalComment": true, "unbindExternalRoot": true,
}

func withExternalRootAdministration(humaAPI huma.API, allowIdentityConnectorAdministration bool) {
	humaAPI.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		operation := ctx.Operation()
		if operation == nil || !externalRootOperationIDs[operation.OperationID] {
			next(ctx)
			return
		}
		if err := ensureExternalRootAdministrationAllowed(ctx.Context(), allowIdentityConnectorAdministration); err != nil {
			writeHostAccessError(ctx, http.StatusForbidden, "integration_administration_forbidden", "connector administration is unavailable to this principal")
			return
		}
		next(ctx)
	})
}

func ensureExternalRootAdministrationAllowed(ctx context.Context, allowIdentityConnectorAdministration bool) error {
	if WebSessionAuthenticated(ctx) || InsecureReadonlyRequest(ctx) || UnauthenticatedPrivateNetworkRequest(ctx) {
		return api.NewError(http.StatusForbidden, "integration_administration_forbidden", "connector administration is unavailable to this principal", "", nil)
	}
	if principal, ok := PrincipalFromContext(ctx); ok {
		if principal.Kind == PrincipalDBToken && allowIdentityConnectorAdministration {
			return nil
		}
		switch principal.Kind {
		case PrincipalDBToken, PrincipalBootstrap, PrincipalTrustedProxy,
			PrincipalTrustedProxyAbsent, PrincipalWebLocal:
			return api.NewError(http.StatusForbidden, "integration_administration_forbidden", "connector administration is unavailable to this principal", "", nil)
		}
	}
	return nil
}
