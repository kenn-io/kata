package projectapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
)

func TestCapabilityCloseRequirementDoesNotDependOnPrincipal(t *testing.T) {
	remote := t.Context()
	ownerLocal := context.WithValue(remote, httpd.OwnerLocalTransportContextKey{}, true)

	require.True(t, instanceAuthInfo(remote, httpd.Config{}).CloseRequiresEvidence)
	require.True(t, httpd.EffectiveUIPolicy(remote, httpd.Config{}, false).Capabilities.CloseRequiresEvidence)
	require.False(t, instanceAuthInfo(ownerLocal, httpd.Config{}).CloseRequiresEvidence)
	require.False(t, httpd.EffectiveUIPolicy(ownerLocal, httpd.Config{}, false).Capabilities.CloseRequiresEvidence)
}
