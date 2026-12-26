package doctorcmd

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/diagnostics"
)

// isolateAgentHomes points every coding agent at an empty home directory.
func isolateAgentHomes(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, p := range agenthook.Profiles() {
		if p.ConfigEnvironment != "" {
			t.Setenv(p.ConfigEnvironment, filepath.Join(home, string(p.Agent)))
		}
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "PI_CODING_AGENT_DIR", "OPENCLAW_STATE_DIR", "OPENCLAW_CONFIG_PATH", "OPENCLAW_PROFILE", "OPENCLAW_HOME", "GROK_HOME", "KIMI_CODE_HOME"} {
		t.Setenv(name, "")
	}
}

func installHooks(t *testing.T, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), append([]string{"agent-hook", "install"}, args...)...)
	return out, err
}

func TestDoctorSelectedWorkspace(t *testing.T) {
	_, workspace := doctorTestEnv(t)
	isolateAgentHomes(t)
	t.Setenv("KATA_SERVER", "http://127.0.0.1:1")
	binary := realdaemon.Program(t, "kata")
	t.Setenv("KATA_TEST_CODEX_AGENT", "normal")
	dir := t.TempDir()
	claude := "claude"
	if runtime.GOOS == "windows" {
		claude += ".exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, claude), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	codexDir := filepath.Dir(realdaemon.Program(t, "codex"))
	t.Setenv("PATH", strings.Join([]string{dir, codexDir, os.Getenv("PATH")}, string(os.PathListSeparator)))
	claudeOutput, err := installHooks(t, "claude", "--executable", binary)
	require.NoError(t, err)
	require.Contains(t, claudeOutput, "installed")
	codexOutput, err := installHooks(t, "codex", "--executable", binary)
	require.NoError(t, err)
	require.Contains(t, codexOutput, "installed")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	t.Setenv("KATA_TEST_EXPECT_WORKSPACE", workspace)
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".claude"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".claude", "settings.local.json"), []byte(`{"disableAllHooks": true}`), 0o600))
	cmd := exec.CommandContext(t.Context(), binary, "doctor", "--workspace", workspace, "--json") //nolint:gosec // Runs the test binary against isolated fixture state.
	output, _ := cmd.Output()
	var report diagnostics.Report
	require.NoError(t, json.Unmarshal(output, &report), string(output))
	seen := map[string]bool{}
	for _, check := range report.Checks {
		if check.ID == "agent.claude" {
			require.Equal(t, "warn", string(check.Status), check.Summary)
			require.Contains(t, check.Fix, "disableAllHooks")
			seen[check.ID] = true
		}
		if check.ID == "agent.codex" {
			require.Equal(t, "ok", string(check.Status), check.Summary)
			seen[check.ID] = true
		}
	}
	require.Len(t, seen, 2)
}
