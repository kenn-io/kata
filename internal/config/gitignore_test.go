package config_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestEnsureGitignoreEntryOverridesNegation(t *testing.T) {
	for _, negation := range []string{"!.kata.local.toml", "!.kata.local.*", "!/.kata.local.toml", "!**/.kata.local.toml", "!.kata.local.toml ", "!.kata.local.*\r", "!.kata.local.tom[!k]", `!.kata.local\.toml`} {
		t.Run(negation, func(t *testing.T) {
			dir := t.TempDir()
			var env []string
			for _, item := range os.Environ() {
				if !strings.HasPrefix(item, "GIT_") {
					env = append(env, item)
				}
			}
			env = append(env, "GIT_CONFIG_GLOBAL="+filepath.Join(dir, "gitconfig"), "GIT_CONFIG_NOSYSTEM=1")
			git := func(args ...string) error {
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // The directory and arguments are test fixtures.
				cmd.Env = env
				return cmd.Run()
			}
			require.NoError(t, git("init", "--quiet"))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".kata.local.toml\n"+negation+"\n"), 0o600))
			err := git("check-ignore", "--no-index", "-q", ".kata.local.toml")
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, 1, exitErr.ExitCode())
			_, err = config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.NoError(t, git("check-ignore", "--no-index", "-q", ".kata.local.toml"))
			changed, err := config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.False(t, changed)
		})
	}
}

func TestEnsureGitignoreEntryLeavesUnrelatedRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitignore")
	original := []byte(".kata.local.toml\nnode_modules/\n!.important.log\n!other\\ file\n!unrelated[\n")
	require.NoError(t, os.WriteFile(path, original, 0o600))
	changed, err := config.EnsureGitignoreEntry(dir, ".kata.local.toml")
	require.NoError(t, err)
	require.False(t, changed)
	got, err := os.ReadFile(path) //nolint:gosec // The path is a temporary test fixture.
	require.NoError(t, err)
	require.Equal(t, original, got)
}
