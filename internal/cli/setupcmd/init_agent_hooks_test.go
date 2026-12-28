package setupcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestInitNativeProjectHookBundle(t *testing.T) {
	isolateAgentHookHomes(t)
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	realdaemon.RunCLI(t, env, dir, "init", "--with-agent-hooks", "codex", "--with-agent-hooks", "pi")
	entries, err := inspectAgentHookEntries(agenthook.AgentCodex, filepath.Join(dir, ".codex", "hooks.json"))
	require.NoError(t, err)
	contract, start, end := kitAgentHookConfigured(agenthook.AgentCodex, entries)
	require.True(t, contract)
	require.True(t, start)
	require.True(t, end)
	data, err := os.ReadFile(filepath.Join(dir, ".pi", "extensions", "kata.js")) //nolint:gosec // G304: fixture file is created by the test under its temporary home or SDK setup.
	require.NoError(t, err)
	meta, err := parsePiAgentHookMetadata(data)
	require.NoError(t, err)
	require.Equal(t, "project", meta.Scope)
	require.True(t, meta.Attention)
}

func TestInitNativeProjectHookRejectsUnsupportedBeforeWrites(t *testing.T) {
	home := isolateAgentHookHomes(t)
	dir := filepath.Join(home, "new-workspace")
	require.NoError(t, os.MkdirAll(dir, 0700))
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "init", "--with-agent-hooks", "hermes", "--workspace", dir)
	require.ErrorContains(t, err, "no verified project")
	_, err = os.Stat(filepath.Join(dir, ".kata.toml"))
	require.True(t, os.IsNotExist(err))
}

func TestInitAgentHooksReportsForeignProjectHook(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "kata agent-hook attention-native claude start", "_managedBy": "fixture-manager:x"}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})
	plan, results, err := planInitAgentHookSelection(t.Context(), []string{"claude"}, dir, true, "")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "partial", results[0].State)
	require.Contains(t, results[0].Reason, "fixture-manager")
	require.Contains(t, results[0].Reason, "kata agent-hook install claude --local --replace")
	require.False(t, nativeAgentHookPlanChanged(plan))
}

func TestInitCodexForeignHookPreservesWorkspaceContract(t *testing.T) {
	isolateAgentHookHomes(t)
	userCodexContractFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".codex", "hooks.json")
	before := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-contract-hook"}]},{"hooks":[{"type":"command","command":"kata agent-hook attention-native codex start","_managedBy":"fixture-manager:x"}]}]}}`
	writeCodexFixture(t, path, before)
	plan, results, err := planInitAgentHookSelection(t.Context(), []string{"codex"}, dir, true, "")
	require.NoError(t, err)
	require.Len(t, results, 1)
	changed, err := publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	require.False(t, changed)
	after, err := os.ReadFile(path) //nolint:gosec // fixture under TempDir
	require.NoError(t, err)
	require.Equal(t, before, string(after))
	changed, warnings, err := applyCodexHooks(t.Context(), dir)
	require.ErrorContains(t, err, "fixture-manager")
	require.False(t, changed)
	require.Empty(t, warnings)
	after, err = os.ReadFile(path) //nolint:gosec // fixture under TempDir
	require.NoError(t, err)
	require.Equal(t, before, string(after))
}
