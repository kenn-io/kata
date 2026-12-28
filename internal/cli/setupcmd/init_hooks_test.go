package setupcmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func readSettings(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".claude", "settings.json")) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	return settings
}

// Claude on Windows receives the executable and arguments separately.
func expectedHookHandler(mode string) map[string]any {
	if runtime.GOOS == "windows" {
		return map[string]any{
			"type":    "command",
			"command": "kata",
			"args":    []any{"attention-hook", mode},
		}
	}
	return map[string]any{
		"type":    "command",
		"command": "kata attention-hook " + mode,
	}
}

func TestApplyClaudeHooksReportsForeignAttention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	settings := `{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"kata attention-hook start","_managedBy":"other:hook"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(settings), 0o600))
	changed, err := applyClaudeHooks(dir)
	require.ErrorContains(t, err, "other")
	assert.False(t, changed)
	got, err := os.ReadFile(path) //nolint:gosec // fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, settings, string(got))
}

func TestApplyClaudeHooks_MigratesExactLegacyHandlers(t *testing.T) {
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	legacy := `{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"kata","args":["attention-hook","start"]},{"type":"command","command":"kata attention-hook start"},{"type":"command","command":"kata attention-hook start --source kata-agent-hook-start"},{"type":"command","command":"notify-session"}]}],"SessionEnd":[{"matcher":"logout|prompt_input_exit|bypass_permissions_disabled|other","hooks":[{"type":"command","command":"kata","args":["attention-hook","end"]},{"type":"command","command":"kata attention-hook end"},{"type":"command","command":"kata attention-hook end --source kata-agent-hook-end"}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(legacy), 0o644)) //nolint:gosec // test fixture under TempDir

	changed, err := applyClaudeHooks(dir)
	require.NoError(t, err)
	assert.True(t, changed)
	hooks := readSettings(t, dir)["hooks"].(map[string]any)
	var starts []any
	for _, raw := range hooks["SessionStart"].([]any) {
		group := raw.(map[string]any)
		assert.Equal(t, "startup|resume|clear", group["matcher"])
		starts = append(starts, group["hooks"].([]any)...)
	}
	start := expectedHookHandler("start")
	end := expectedHookHandler("end")
	if runtime.GOOS == "windows" {
		start["args"] = []any{"attention-hook", "start", "--source", "kata-agent-hook-start"}
		end["args"] = []any{"attention-hook", "end", "--source", "kata-agent-hook-end"}
	} else {
		start["command"] = "kata attention-hook start --source kata-agent-hook-start"
		end["command"] = "kata attention-hook end --source kata-agent-hook-end"
	}
	assert.Equal(t, []any{start, map[string]any{"type": "command", "command": "notify-session"}}, starts)
	assert.Equal(t, []any{map[string]any{
		"matcher": "logout|prompt_input_exit|bypass_permissions_disabled|other",
		"hooks":   []any{end},
	}}, hooks["SessionEnd"])
}

func TestApplyClaudeHooks_PreservesCommandsContainingOldMarker(t *testing.T) {
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o750))
	userCommand := "notify-wrapper kata attention-hook start"
	settings := `{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"` + userCommand + `"},{"type":"command","command":"kata attention-hook start --source custom.txt","timeout":5}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644)) //nolint:gosec // test fixture under TempDir

	_, err := applyClaudeHooks(dir)
	require.NoError(t, err)
	hooks := readSettings(t, dir)["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	assert.Equal(t, []any{
		map[string]any{"type": "command", "command": userCommand},
		map[string]any{"type": "command", "command": "kata attention-hook start --source custom.txt", "timeout": float64(5)},
	}, groups[0].(map[string]any)["hooks"])
}

func TestApplyClaudeHooks_RefusesSymlinks(t *testing.T) {
	t.Run("config directory", func(t *testing.T) {
		dir := t.TempDir()
		outside := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(dir, ".claude")))

		_, err := applyClaudeHooks(dir)
		require.Error(t, err)

		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})

	t.Run("settings file", func(t *testing.T) {
		dir := t.TempDir()
		claudeDir := filepath.Join(dir, ".claude")
		require.NoError(t, os.MkdirAll(claudeDir, 0o750))
		victim := filepath.Join(dir, "victim.json")
		require.NoError(t, os.WriteFile(victim, []byte("{}"), 0o644)) //nolint:gosec // test fixture under TempDir
		require.NoError(t, os.Symlink(victim, filepath.Join(claudeDir, "settings.json")))

		_, err := applyClaudeHooks(dir)
		require.Error(t, err)

		got, err := os.ReadFile(victim) //nolint:gosec // test fixture under TempDir
		require.NoError(t, err)
		assert.Equal(t, "{}", string(got))
	})
}

func TestApplyClaudeHooksKeepsConfigFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, ".claude", "settings.json")
	require.NoError(t, os.Mkdir(filepath.Dir(configPath), 0o700))
	require.NoError(t, os.WriteFile(configPath, []byte(`{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"kata","args":["attention-hook","start"]},{"type":"command","command":"notify-session"}]}]}}`), 0o600))
	require.NoError(t, os.Chmod(configPath, 0o640)) //nolint:gosec // exercise preservation of a non-default mode

	changed, err := applyClaudeHooks(dir)
	require.NoError(t, err)
	require.True(t, changed)

	info, err := os.Stat(configPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	data, err := os.ReadFile(configPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(data), "kata attention-hook start")
	assert.NotContains(t, string(data), "args")
	assert.Contains(t, string(data), "notify-session")
}

func TestApplyCodexHooksReportsForeignAsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".codex", "hooks.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native codex start","_managedBy":"other:hook"}]}]}}`), 0o600))
	changed, _, err := applyCodexHooks(t.Context(), dir)
	require.ErrorContains(t, err, "other")
	require.False(t, changed)
}

func TestInitMachineModesNameForeignHookOwner(t *testing.T) {
	for _, tc := range []struct {
		file, agent string
		args        []string
	}{
		{".claude/settings.json", "claude", []string{"--with-hooks"}},
		{".codex/hooks.json", "codex", []string{"--with-codex-hooks"}},
		{".claude/settings.json", "claude", []string{"--with-agent-hooks", "claude"}},
	} {
		for _, mode := range []string{"--json", "--agent"} {
			t.Run(tc.args[0]+mode, func(t *testing.T) {
				isolateAgentHookHomes(t)
				env := testenv.New(t)
				dir := t.TempDir()
				clitest.RunGit(t, dir, "init", "--quiet")
				clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example-org/example-workspace.git")
				path := filepath.Join(dir, tc.file)
				writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native " + tc.agent + " start", "_managedBy": "fixture-manager:x"}}}}}})
				stderr := captureProcessStderr(t, func() {
					realdaemon.RunCLI(t, env, dir, append([]string{"init", mode}, tc.args...)...)
				})
				assert.Equal(t, 1, strings.Count(stderr, "fixture-manager"), stderr)
			})
		}
	}
}
