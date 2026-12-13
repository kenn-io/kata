package githubsync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecCommandRunnerFindsGitHubCLIInstalledAfterStart(t *testing.T) {
	programFiles := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("ProgramFiles", programFiles)

	_, _, err := execCommandRunner{}.Run(t.Context(), "gh")
	require.ErrorIs(t, err, os.ErrNotExist)

	installed := filepath.Join(programFiles, "GitHub CLI", "gh.exe")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o750))
	require.NoError(t, os.WriteFile(installed, []byte("not a program"), 0o600))

	// Windows refusing to start the dummy file shows the runner picked it.
	_, _, err = execCommandRunner{}.Run(t.Context(), "gh")
	require.Error(t, err)
	assert.NotErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, err.Error(), installed)
}
