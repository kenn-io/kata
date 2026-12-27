package setupcmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func TestE2E_InitWithCodexHooksRunsOwnershipMarkedCommands(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	configPath := filepath.Join(dir, ".codex", "hooks.json")
	foreign := map[string]any{"type": "command", "command": "example-tool contract"}
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionStart": []any{
		map[string]any{"hooks": []any{foreign}},
	}}})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o700))
	require.NoError(t, os.WriteFile(configPath, data, 0o600)) //nolint:gosec // Test config lives under the isolated workspace.

	_, _, err = applyCodexHooks(t.Context(), dir)
	require.NoError(t, err)
	entries, err := inspectAgentHookEntries(agenthook.AgentCodex, configPath)
	require.NoError(t, err)
	var contractArgs []string
	for _, entry := range entries {
		if entry.Kind != contractHook {
			continue
		}
		marker, ok := agentHookEntryOwnershipSource(entry)
		require.True(t, ok)
		_, ok = agentSetupHookOwnershipToken(marker, contractHook)
		require.True(t, ok)
		argv, ok := literalAgentHookWords(entry.Command, false, false)
		require.True(t, ok)
		require.NotEmpty(t, argv)
		contractArgs = argv[1:]
		break
	}
	require.NotEmpty(t, contractArgs)
	require.Contains(t, contractArgs, "--ownership-marker")

	ref := realdaemon.CreateIssue(t, env, pid, "session hook ownership")
	t.Setenv("KATA_REF", ref)
	contract := realdaemon.RunCLI(t, env, dir, contractArgs...)
	var response struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	require.NoError(t, json.Unmarshal([]byte(contract), &response))
	assert.Equal(t, agentguide.Contract, response.HookSpecificOutput.AdditionalContext)
}

func TestE2E_InitWithCodexHooks_DedupeAndRestore(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example-org/example-workspace.git")
	t.Setenv("CODEX_HOME", t.TempDir())
	realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	userPath := userCodexContractFixture(t)
	stderr := captureProcessStderr(t, func() {
		realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	})
	assert.Contains(t, stderr, "removed workspace contract hook: "+userPath+" already injects it")
	assert.NotContains(t, stderr, "re-trust")
	assert.Equal(t, []any{map[string]any{"matcher": codexSessionStartMatcher, "hooks": []any{expectedCodexHandler()}}},
		readCodexHooks(t, dir)["hooks"].(map[string]any)["SessionStart"])

	path := filepath.Join(dir, ".codex", "hooks.json")
	first, err := os.ReadFile(path) //nolint:gosec // test-owned config under TempDir
	require.NoError(t, err)
	stderr = captureProcessStderr(t, func() {
		realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	})
	assert.Empty(t, stderr)
	second, err := os.ReadFile(path) //nolint:gosec // test-owned config under TempDir
	require.NoError(t, err)
	assert.Equal(t, first, second)

	require.NoError(t, os.Remove(userPath))
	realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	assert.Equal(t, expectedCodexSessionStartGroups(), readCodexHooks(t, dir)["hooks"].(map[string]any)["SessionStart"])
}

func TestE2E_InitWithCodexHooks_KeepsTrackedDuplicate(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example-org/example-workspace.git")
	t.Setenv("CODEX_HOME", t.TempDir())
	realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	path := filepath.Join(dir, ".codex", "hooks.json")
	before, err := os.ReadFile(path) //nolint:gosec // test-owned config under TempDir
	require.NoError(t, err)
	clitest.RunGit(t, dir, "add", "--", ".codex/hooks.json")
	userPath := userCodexContractFixture(t)
	stderr := captureProcessStderr(t, func() {
		realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
	})
	assert.Contains(t, stderr, "kept workspace contract hook: .codex/hooks.json is tracked; "+userPath+" also injects it")
	after, err := os.ReadFile(path) //nolint:gosec // test-owned config under TempDir
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestE2E_InitWithCodexHooks_DedupeMachineOutput(t *testing.T) {
	for _, mode := range []string{"--json", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			env := testenv.New(t)
			dir := t.TempDir()
			clitest.RunGit(t, dir, "init", "--quiet")
			clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example-org/example-workspace.git")
			t.Setenv("CODEX_HOME", t.TempDir())
			realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks")
			userCodexContractFixture(t)
			var output string
			stderr := captureProcessStderr(t, func() {
				output = realdaemon.RunCLI(t, env, dir, "init", "--with-codex-hooks", mode)
			})
			assert.Empty(t, stderr)
			assert.Len(t, readCodexHooks(t, dir)["hooks"].(map[string]any)["SessionStart"], 1)
			if mode == "--json" {
				var parsed map[string]any
				require.NoError(t, json.Unmarshal([]byte(output), &parsed))
				assert.NotEmpty(t, parsed["project"])
			} else {
				assert.Contains(t, output, "OK init")
			}
		})
	}
}
