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

func TestEnsureGitignoreEntry(t *testing.T) {
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, tc := range []struct {
		name, contents string
		wantChange     bool
	}{
		{"absent", "", true},
		{"present", ".kata.local.toml\n", false},
		{"exact negation", ".kata.local.toml\n!.kata.local.toml\n", true},
		{"glob negation", ".kata.local.toml\n!*.toml\n", true},
		{"unrelated negation", ".kata.local.toml\n!keep.toml\n", false},
		{"unrelated glob", ".kata.local.toml\n!*.go\n", false},
		{"anchored negation", ".kata.local.toml\n!/.kata.local.toml\n", true},
		{"recursive negation", ".kata.local.toml\n!**/.kata.local.toml\n", true},
		{"other directory", ".kata.local.toml\n!/other/.kata.local.toml\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "init", "--quiet") //nolint:gosec // The directory is a temporary test fixture.
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			if tc.contents != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(tc.contents), 0o600))
			}
			changed, err := config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.Equal(t, tc.wantChange, changed)
			cmd = exec.CommandContext(t.Context(), "git", "-C", dir, "check-ignore", "--no-index", "-q", ".kata.local.toml") //nolint:gosec // The directory is a temporary test fixture.
			output, err = cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			changed, err = config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.False(t, changed)
		})
	}
}
