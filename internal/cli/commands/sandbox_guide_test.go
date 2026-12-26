package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

// Commands copied from the guide must parse against the real command tree, and
// its delivery script must not fall back to another token.
func TestSandboxGuideCommandsExist(t *testing.T) {
	page, err := os.ReadFile("../../../docs/operations/sandbox-workers.md")
	require.NoError(t, err)
	var commands []string
	var delivery string
	for _, block := range strings.Split(string(page), "```sh\n")[1:] {
		script, _, ok := strings.Cut(block, "```")
		require.True(t, ok)
		if strings.Contains(script, "/run/kata/token") {
			delivery = strings.ReplaceAll(script, "/run/kata/token", "./token")
		}
		parsed, err := clitest.HelpCommandLines(script, false)
		require.NoError(t, err)
		commands = append(commands, parsed...)
	}
	require.NotEmpty(t, commands)
	for _, line := range commands {
		require.NoError(t, clitest.ValidateHelpCommand(line), line)
	}
	require.NotEmpty(t, delivery)
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"valid", "fixture-token"},
		{"missing", ""},
		{"whitespace", " \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("sh"); err != nil {
				t.Skip("delivery requires a POSIX shell")
			}
			dir := t.TempDir()
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "token"), []byte(tc.token), 0o600))
			}
			script := `kata() { echo "$KATA_AUTH_TOKEN" >> calls; }
` + delivery
			cmd := exec.CommandContext(t.Context(), "sh", "-c", script) //nolint:gosec // Trusted guide block with a recording shell function.
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/usr/bin:/bin", "KATA_AUTH_TOKEN=fallback"}
			out, err := cmd.CombinedOutput()
			calls := filepath.Join(dir, "calls")
			if strings.TrimSpace(tc.token) == "" {
				require.Error(t, err)
				require.NoFileExists(t, calls)
				return
			}
			require.NoError(t, err, "%s", out)
			got, err := os.ReadFile(calls) //nolint:gosec // Test-owned recording.
			require.NoError(t, err)
			require.Equal(t, tc.token+"\n", string(got))
		})
	}
}
