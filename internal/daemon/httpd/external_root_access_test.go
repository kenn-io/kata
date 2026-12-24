package httpd

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExternalRootOperationsAreRestrictedIntegrationAdministration(t *testing.T) {
	for _, operationID := range []string{
		"listConnectors", "getConnectorStatus", "listConnectorFields", "mapConnectorField", "unmapConnectorField",
		"bindExternalRoot", "getExternalRootBridge", "reconcileExternalRootBridge", "reconcileExternalRootByKey",
		"pauseExternalRootBridge", "resumeExternalRootBridge", "resolveExternalField", "resolveExternalComment", "unbindExternalRoot",
	} {
		policy, ok := LookupHostOperationPolicy(operationID)
		require.True(t, ok, operationID)
		assert.Equal(t, hostOperationIntegrationAdministration, policy.Kind, operationID)
		assert.True(t, policy.restricted, operationID)
		if operationID != "listConnectors" && operationID != "getConnectorStatus" && operationID != "listConnectorFields" && operationID != "getExternalRootBridge" {
			assert.True(t, policy.Mutation, operationID)
		}
	}
}

func TestExternalRootAdministrationPolicy(t *testing.T) {
	dbPrincipal := Principal{Kind: PrincipalDBToken, Actor: "operator", TokenID: 7}
	tests := []struct {
		name          string
		ctx           context.Context
		allowIdentity bool
		wantAllowed   bool
	}{
		{name: "owner local", ctx: t.Context(), wantAllowed: true},
		{name: "static token", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken}), wantAllowed: true},
		{name: "host", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalHost, Actor: "operator", Subject: "example-service"}), wantAllowed: true},
		{name: "DB token default", ctx: WithPrincipal(t.Context(), dbPrincipal)},
		{name: "DB token opted in", ctx: WithPrincipal(t.Context(), dbPrincipal), allowIdentity: true, wantAllowed: true},
		{name: "bootstrap opted in", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalBootstrap}), allowIdentity: true},
		{name: "browser local opted in", ctx: WithWebSession(t.Context(), Principal{Kind: PrincipalWebLocal, Actor: "operator"}), allowIdentity: true},
		{name: "browser DB token opted in", ctx: WithWebSession(t.Context(), dbPrincipal), allowIdentity: true},
		{name: "web local principal opted in", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal, Actor: "operator"}), allowIdentity: true},
		{name: "trusted proxy opted in", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalTrustedProxy, Actor: "operator"}), allowIdentity: true},
		{name: "missing proxy actor opted in", ctx: WithPrincipal(t.Context(), Principal{Kind: PrincipalTrustedProxyAbsent}), allowIdentity: true},
		{name: "insecure readonly opted in", ctx: withInsecureReadonlyRequest(t.Context()), allowIdentity: true},
		{name: "unauthenticated private network opted in", ctx: withUnauthenticatedPrivateNetworkRequest(t.Context()), allowIdentity: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ensureExternalRootAdministrationAllowed(test.ctx, test.allowIdentity)
			if test.wantAllowed {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var apiErr interface{ GetStatus() int }
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusForbidden, apiErr.GetStatus())
		})
	}
}
