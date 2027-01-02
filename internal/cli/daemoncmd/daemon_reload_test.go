package daemoncmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestDaemonReload_NoRunningDaemon_ExitUsage(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "reload")
	require.Error(t, err)
	var ce *cli.Error
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, cli.ExitUsage, ce.ExitCode)
	assert.Contains(t, strings.ToLower(ce.Message), "no daemon")
}
