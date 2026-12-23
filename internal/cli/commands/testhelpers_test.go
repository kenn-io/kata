package commands

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

func TestSetupCLIWorkspaceUsesFastLocalBinding(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	require.NotZero(t, pid)

	require.NoDirExists(t, filepath.Join(dir, ".git"))
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	require.Equal(t, "kata", cfg.Project.Name)

	out := clitest.RunCLI(t, env, dir, "--quiet", "create", "fast fixture issue")
	require.NotEmpty(t, out)
}
