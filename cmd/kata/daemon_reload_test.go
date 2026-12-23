package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
)

func TestDaemonReload_NoRunningDaemon_ExitUsage(t *testing.T) {
	resetFlags(t)
	setupKataEnv(t)

	_, _, err := executeRootCapture(t, t.Context(), "daemon", "reload")
	require.Error(t, err)
	var ce *cli.Error
	require.True(t, errors.As(err, &ce))
	assert.Equal(t, cli.ExitUsage, ce.ExitCode)
	assert.Contains(t, strings.ToLower(ce.Message), "no daemon")
}
