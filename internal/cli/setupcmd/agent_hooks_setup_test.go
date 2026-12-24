package setupcmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

func runHookSetup(t *testing.T, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, append([]string{"agent-hook"}, args...)...)
	return out, err
}

func requireCodexComponents(t *testing.T, path string, contract, start, end bool) {
	t.Helper()
	entries, err := inspectAgentHookEntries(agenthook.AgentCodex, path)
	require.NoError(t, err)
	gotContract, gotStart, gotEnd := kitAgentHookConfigured(agenthook.AgentCodex, entries)
	require.Equal(t, contract, gotContract, "contract")
	require.Equal(t, start, gotStart, "attention start")
	require.Equal(t, end, gotEnd, "attention end")
}

func TestAgentHooksSetupDefaultsAndComponentSelection(t *testing.T) {
	for _, selection := range []string{"default", "--contract-only", "--attention=false", "--attention"} {
		t.Run(selection, func(t *testing.T) {
			isolateAgentHookHomes(t)
			dir := t.TempDir()
			args := []string{"install", "codex", "--scope", "project", "--workspace", dir, "--executable", os.Args[0]}
			if selection != "default" {
				args = append(args, selection)
			}
			_, err := runHookSetup(t, args...)
			require.NoError(t, err)
			full := selection == "default" || selection == "--attention"
			path := filepath.Join(dir, ".codex", "hooks.json")
			requireCodexComponents(t, path, true, full, full)
			_, err = runHookSetup(t, "install", "codex", "--scope", "project", "--workspace", dir, "--executable", os.Args[0], "--contract-only")
			require.NoError(t, err)
			requireCodexComponents(t, path, true, full, full)
			_, err = runHookSetup(t, "uninstall", "codex", "--scope", "project", "--workspace", dir, "--contract-only")
			require.NoError(t, err)
			requireCodexComponents(t, path, false, full, full)
			_, err = runHookSetup(t, "uninstall", "codex", "--scope", "project", "--workspace", dir)
			require.NoError(t, err)
			requireCodexComponents(t, path, false, false, false)
		})
	}
}

func TestCodexSessionEndTimeoutConfigured(t *testing.T) {
	for _, tc := range []struct {
		name, timeout string
		configured    bool
	}{
		{"three seconds", `,"timeout":3`, true},
		{"legacy timeout", `,"timeout":10`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hooks.json")
			data := `{"hooks":{"SessionEnd":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native codex end","commandWindows":"kata agent-hook attention-native codex end"` + tc.timeout + `}]}]}}`
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			requireCodexComponents(t, path, false, false, tc.configured)
		})
	}
}

func TestAgentHooksSetupLocalAndConflictsBeforeWrites(t *testing.T) {
	for _, args := range [][]string{{"--local", "--scope", "user"}, {"--contract-only", "--attention"}, {"--contract-only", "--managed-attention"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			dir := t.TempDir()
			_, err := runHookSetup(t, append([]string{"install", "codex", "--workspace", dir, "--executable", os.Args[0]}, args...)...)
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(dir, ".codex"))
			require.NoDirExists(t, filepath.Join(home, "codex"))
		})
	}
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	_, err := runHookSetup(t, "install", "codex", "--local", "--workspace", dir, "--executable", os.Args[0])
	require.NoError(t, err)
	requireCodexComponents(t, filepath.Join(dir, ".codex", "hooks.json"), true, true, true)
}

func TestAgentHooksSetupDiscoveryUsesAgentSignals(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(map[bool]string{false: "user", true: "local"}[local], func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(home, "codex"), 0700))
			for _, generic := range []string{".github", ".agents"} {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, generic), 0700))
			}
			args := []string{"install", "--workspace", dir, "--executable", os.Args[0], "--json"}
			if local {
				args = append(args, "--local")
			}
			out, err := runHookSetup(t, args...)
			require.NoError(t, err)
			var report struct {
				Results []agentHookMutation `json:"results"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			installed := []string{}
			for _, result := range report.Results {
				if result.Changed {
					installed = append(installed, result.Harness)
				}
			}
			require.Equal(t, []string{"codex"}, installed)
			path := filepath.Join(home, "codex", "hooks.json")
			if local {
				path = filepath.Join(dir, ".codex", "hooks.json")
			}
			requireCodexComponents(t, path, true, true, true)
			require.NoFileExists(t, filepath.Join(dir, ".github", "hooks", "kata.json"))
			require.NoFileExists(t, filepath.Join(dir, ".agents", "hooks.json"))
		})
	}
}

func TestAgentHooksSetupExplicitTargetsRemainDeterministic(t *testing.T) {
	home := isolateAgentHookHomes(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, "claude"), 0700))
	_, err := runHookSetup(t, "install", "codex", "--executable", os.Args[0])
	require.NoError(t, err)
	requireCodexComponents(t, filepath.Join(home, "codex", "hooks.json"), true, true, true)
	require.NoFileExists(t, filepath.Join(home, "claude", "settings.json"))
}

func TestAgentHooksSetupBareStatusBothScopes(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	_, err := runHookSetup(t, "install", "codex", "--local", "--workspace", dir, "--executable", os.Args[0])
	require.NoError(t, err)
	out, err := runHookSetup(t, "status", "--workspace", dir, "--json")
	require.NoError(t, err)
	var report agentHookStatusReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	found := map[string]bool{}
	for _, row := range slices.Concat(report.Harnesses, report.Workspace.Harnesses) {
		if row.Harness == "codex" {
			found[row.Scope] = row.Configured.Contract
		}
	}
	require.Equal(t, map[string]bool{"user": false, "project": true}, found)
	out, err = runHookSetup(t, "status", "codex", "--workspace", dir, "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Harnesses, 1)
	require.Equal(t, "user", report.Harnesses[0].Scope)
}

func TestAgentHooksContractFalseInstallUninstallAndPreferences(t *testing.T) {
	t.Run("user install removes owned contract, preserves foreign, records and clears preference", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		path := filepath.Join(home, "claude", "settings.json")
		foreign := map[string]any{"type": "command", "command": "custom-contract-tool"}
		writeAgentHookConfig(t, path, map[string]any{
			"hooks": map[string]any{
				"SessionStart": []any{map[string]any{"hooks": []any{foreign}}},
			},
		})
		_, err := runHookSetup(t, "install", "claude", "--executable", os.Args[0])
		require.NoError(t, err)
		cfgPath, err := config.DaemonConfigPath()
		require.NoError(t, err)
		require.NoFileExists(t, cfgPath)

		out, err := runHookSetup(t, "install", "claude", "--contract=false", "--executable", os.Args[0], "--dry", "--json")
		require.NoError(t, err)
		var dry struct {
			Results []agentHookMutation `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &dry))
		require.Len(t, dry.Results, 1)
		require.False(t, dry.Results[0].Selected.Contract)
		require.True(t, dry.Results[0].Selected.Attention)
		require.True(t, dry.Results[0].Before.Contract)
		require.False(t, dry.Results[0].After.Contract)
		require.True(t, dry.Results[0].After.AttentionStart)
		require.True(t, dry.Results[0].After.AttentionEnd)
		require.NoFileExists(t, cfgPath)

		out, err = runHookSetup(t, "install", "claude", "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		require.Contains(t, out, "installed")
		entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
		require.NoError(t, err)
		contract, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
		require.False(t, contract)
		require.True(t, start)
		require.True(t, end)
		var foreignFound bool
		for _, entry := range entries {
			if entry.Command == "custom-contract-tool" {
				foreignFound = true
			}
		}
		require.True(t, foreignFound, "foreign hook must be preserved")
		prefs, err := config.ReadAgentHooksConfig()
		require.NoError(t, err)
		require.False(t, prefs.ContractEnabled("claude"))

		// Second attention-only install is idempotent.
		out, err = runHookSetup(t, "install", "claude", "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		require.Contains(t, out, "unchanged")

		// Default reinstall restores contract hook and clears contract = false.
		out, err = runHookSetup(t, "install", "claude", "--executable", os.Args[0])
		require.NoError(t, err)
		require.Contains(t, out, "installed")
		entries, err = inspectAgentHookEntries(agenthook.AgentClaude, path)
		require.NoError(t, err)
		contract, start, end = kitAgentHookConfigured(agenthook.AgentClaude, entries)
		require.True(t, contract)
		require.True(t, start)
		require.True(t, end)
		prefs, err = config.ReadAgentHooksConfig()
		require.NoError(t, err)
		require.True(t, prefs.ContractEnabled("claude"))
	})

	t.Run("uninstall --contract=false removes attention only and leaves config.toml untouched", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		path := filepath.Join(home, "claude", "settings.json")
		_, err := runHookSetup(t, "install", "claude", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "uninstall", "claude", "--contract=false")
		require.NoError(t, err)
		entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
		require.NoError(t, err)
		contract, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
		require.True(t, contract)
		require.False(t, start)
		require.False(t, end)
		cfgPath, err := config.DaemonConfigPath()
		require.NoError(t, err)
		require.NoFileExists(t, cfgPath)
	})

	t.Run("project scope and explicit --config do not write user preference", func(t *testing.T) {
		isolateAgentHookHomes(t)
		dir := t.TempDir()
		_, err := runHookSetup(t, "install", "codex", "--local", "--workspace", dir, "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		requireCodexComponents(t, filepath.Join(dir, ".codex", "hooks.json"), false, true, true)
		cfgPath, err := config.DaemonConfigPath()
		require.NoError(t, err)
		require.NoFileExists(t, cfgPath)

		explicit := filepath.Join(t.TempDir(), "custom-hooks.json")
		_, err = runHookSetup(t, "install", "codex", "--config", explicit, "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		requireCodexComponents(t, explicit, false, true, true)
		require.NoFileExists(t, cfgPath)
	})

	t.Run("pi and extra providers honor --contract=false on install and uninstall", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		_, err := runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		piPath := filepath.Join(home, ".pi", "agent", "extensions", "kata.js")
		_, err = runHookSetup(t, "install", "pi", "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		data, err := os.ReadFile(piPath) //nolint:gosec // G304: isolated test fixture.
		require.NoError(t, err)
		meta, err := parsePiAgentHookMetadata(data)
		require.NoError(t, err)
		require.False(t, meta.Contract)
		require.True(t, meta.Attention)

		_, err = runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "uninstall", "pi", "--contract=false")
		require.NoError(t, err)
		data, err = os.ReadFile(piPath) //nolint:gosec // G304: isolated test fixture.
		require.NoError(t, err)
		meta, err = parsePiAgentHookMetadata(data)
		require.NoError(t, err)
		require.True(t, meta.Contract)
		require.False(t, meta.Attention)
	})

	t.Run("conflicting flags fail before writes", func(t *testing.T) {
		for _, args := range [][]string{
			{"install", "claude", "--contract=false", "--attention=false"},
			{"install", "claude", "--contract-only", "--contract=false"},
			{"install", "pi", "--contract=false", "--source", "prompt.txt"},
			{"install", "openclaw", "--contract=false", "--share-inbox"},
			{"uninstall", "claude", "--contract=false", "--attention=false"},
			{"uninstall", "claude", "--contract-only", "--contract=false"},
		} {
			t.Run(strings.Join(args, "_"), func(t *testing.T) {
				home := isolateAgentHookHomes(t)
				_, err := runHookSetup(t, args...)
				require.Error(t, err)
				require.NoDirExists(t, filepath.Join(home, "claude"))
				cfgPath, cfgErr := config.DaemonConfigPath()
				require.NoError(t, cfgErr)
				require.NoFileExists(t, cfgPath)
			})
		}
	})
}
