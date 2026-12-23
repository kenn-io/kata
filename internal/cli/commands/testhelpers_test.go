package commands

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
)

func TestSetupCLIWorkspaceUsesFastLocalBinding(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	require.NotZero(t, pid)

	require.NoDirExists(t, filepath.Join(dir, ".git"))
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	require.Equal(t, "kata", cfg.Project.Name)

	out := realdaemon.RunCLI(t, env, dir, "--quiet", "create", "fast fixture issue")
	require.NotEmpty(t, out)
}
