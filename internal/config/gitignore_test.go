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
		{"unrelated negation", ".kata.local.toml\n!keep.toml\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "init", "--quiet")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			if tc.contents != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(tc.contents), 0o644))
			}
			changed, err := config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.Equal(t, tc.wantChange, changed)
			cmd = exec.CommandContext(t.Context(), "git", "-C", dir, "check-ignore", "--no-index", "-q", ".kata.local.toml")
			output, err = cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			changed, err = config.EnsureGitignoreEntry(dir, ".kata.local.toml")
			require.NoError(t, err)
			require.False(t, changed)
		})
	}
}
