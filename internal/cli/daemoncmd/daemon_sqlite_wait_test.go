package daemoncmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestPreflightDaemonSQLiteBusyTimeout(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SQLITE_BUSY_TIMEOUT", "2s")
	startup, err := preflightDaemonStartup(t.Context(), "", false, false)
	require.NoError(t, err)
	require.Equal(t, 2*time.Second, startup.StoreConfig.SQLiteBusyTimeout)
	t.Setenv("KATA_SQLITE_BUSY_TIMEOUT", "0s")
	_, err = preflightDaemonStartup(t.Context(), "", false, false)
	require.ErrorContains(t, err, "storage.sqlite.busy_timeout")
}
