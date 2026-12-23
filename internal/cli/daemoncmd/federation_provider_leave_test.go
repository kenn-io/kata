package daemoncmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testenv"
)

func TestProviderCleanupStartupReportsUnreadableCredentials(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "credentials.toml"), []byte("[invalid"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workers := NewDaemonWorkerGroup()
	var health func() api.FederationConfigHealth
	require.NotPanics(t, func() {
		health, _, _ = StartFederationConfigReconciler(ctx, workers, nil, &config.DaemonConfig{}, env.DB, nil, nil, nil, nil)
	})
	require.NotNil(t, health)
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 3*time.Second)
	defer stopWaiting()
	require.True(t, workers.Wait(waitCtx))
	assert.Equal(t, "credential_io", health().LastErrorCategory)
	assert.Positive(t, health().Pending)
}
