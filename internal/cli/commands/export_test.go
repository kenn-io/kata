package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestExportActiveLocalProfile(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	profile := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	_, err := profile.CreateProject(t.Context(), "profile-project")
	require.NoError(t, err)
	uid := profile.InstanceUID()
	require.NoError(t, profile.Close())
	clitest.WriteActiveExportProfile(t, home, home, uid)

	path := filepath.Join(t.TempDir(), "requested.db")
	requested := realdaemon.OpenKataTestDB(t, path)
	_, err = requested.CreateProject(t.Context(), "requested-project")
	require.NoError(t, err)
	require.NoError(t, requested.Close())

	for _, key := range []string{"KATA_DSN", "KATA_DB"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("KATA_DSN", "")
			t.Setenv(key, path)
			output := filepath.Join(home, key+".jsonl")
			_, err := realdaemon.RunCmdOutput(t, nil, "export", "--allow-running-daemon", "--output", output)
			require.NoError(t, err)
			data, err := os.ReadFile(output) //nolint:gosec // test fixture under TempDir
			require.NoError(t, err)
			assert.Contains(t, string(data), "requested-project")
			assert.NotContains(t, string(data), "profile-project")
		})
	}

	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "  ")
	output := filepath.Join(home, "implicit.jsonl")
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "KATA_DSN=/path/to/kata.db kata export")
	help, err := realdaemon.RunCmdOutput(t, nil, "export", "--help")
	require.NoError(t, err)
	assert.Contains(t, help, "KATA_DSN=/path/to/kata.db kata export")
	assert.Contains(t, help, "KATA_POSTGRES_SCHEMA")
	assert.NoFileExists(t, output)

	t.Setenv("KATA_DSN", filepath.Join(home, "missing.db"))
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--allow-running-daemon", "--output", output)
	require.Error(t, err)
	assert.NoFileExists(t, output)
	assert.NoFileExists(t, filepath.Join(home, "missing.db"))

	t.Setenv("KATA_DSN", path)
	_, err = realdaemon.RunCmdOutput(t, nil, "mcp", "serve", "--all", "--storage-root", t.TempDir(), "--storage-target", "invalid")
	ce = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "host-local")
}
