package issueapi

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testfix"
)

func TestRefreshFederationBaselineAfterPurgeIgnoresCanceledRequestContext(t *testing.T) {
	store := testfix.OpenStore(t)
	project, _ := daemontest.CreateClaimGateHelperIssue(t, store)
	daemontest.EnableClaimGateHelperHub(t, store, project.ID)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := refreshFederationBaselineAfterPurge(ctx, httpd.Config{DB: store}, project.ID, "agent")

	require.NoError(t, err)
}
