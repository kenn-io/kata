package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/diagnostics"
)

func TestDoctorSelectedWorkspace(t *testing.T) {
	isolateAgentHookHomes(t)
	_, workspace := doctorTestEnv(t)
	t.Setenv("KATA_SERVER", "http://127.0.0.1:1")
	binary := filepath.Join(t.TempDir(), executableName("kata"))
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".") //nolint:gosec // Builds this isolated package's test binary.
	out, err := build.CombinedOutput()
	require.NoError(t, err, string(out))
	installCodexAgentFixture(t, "normal")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("claude")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	claudeOutput, err := runHookSetup(t, "install", "claude", "--executable", binary)
	require.NoError(t, err)
	require.Contains(t, claudeOutput, "installed")
	codexOutput, err := runHookSetup(t, "install", "codex", "--executable", binary)
	require.NoError(t, err)
	require.Contains(t, codexOutput, "installed")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	t.Setenv("KATA_TEST_EXPECT_WORKSPACE", workspace)
	writeAgentHookConfig(t, filepath.Join(workspace, ".claude", "settings.local.json"), map[string]any{"disableAllHooks": true})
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

func TestDoctorBareCodexExecutable(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "normal")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("kata")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err := runHookSetup(t, "install", "codex", "--executable", "kata")
	require.NoError(t, err)
	path := filepath.Join(home, "codex", "hooks.json")
	before, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	t.Setenv("TEST_HOOK_TRUST", "untrusted")
	check := doctorAgent(t.Context(), "codex")
	require.Equal(t, "warn", string(check.Status), check.Summary)
	require.Equal(t, "kata agent setup", check.Fix)
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestDoctorAgentCodexTrust(t *testing.T) {
	isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "normal")
	t.Setenv("TEST_HOOK_TRUST", "untrusted")
	_, err := runAgentSetup(t, "codex")
	require.Error(t, err)
	check := doctorAgent(t.Context(), "codex")
	require.Equal(t, "warn", string(check.Status))
	require.Contains(t, check.Summary, "3 Kata hooks wait for review")
	require.Contains(t, check.Fix, "/hooks")
}

func TestDoctorClaudeHooksAndAbsentCodex(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	_, err := runAgentSetup(t, "claude")
	require.NoError(t, err)
	path := filepath.Join(home, "claude", "settings.json")
	t.Run("disabled", func(t *testing.T) {
		doc := readAgentHookConfig(t, path)
		doc["disableAllHooks"] = true
		writeAgentHookConfig(t, path, doc)
		check := doctorAgent(t.Context(), "claude")
		require.Equal(t, "warn", string(check.Status))
		require.Contains(t, check.Fix, "disableAllHooks")
		delete(doc, "disableAllHooks")
		writeAgentHookConfig(t, path, doc)
	})
	t.Run("missing attention end", func(t *testing.T) {
		doc := readAgentHookConfig(t, path)
		delete(doc["hooks"].(map[string]any), "SessionEnd")
		writeAgentHookConfig(t, path, doc)
		check := doctorAgent(t.Context(), "claude")
		require.Equal(t, "warn", string(check.Status), check.Summary)
		require.Contains(t, check.Summary, "attention end hook is not installed")
		require.Equal(t, "kata agent setup", check.Fix)
	})
	t.Run("absent codex", func(t *testing.T) {
		require.Equal(t, "info", string(doctorAgent(t.Context(), "codex").Status))
	})
}

func TestDoctorAgentAttentionOnlyAndMissingContract(t *testing.T) {
	t.Run("attention-only with preference is ok", func(t *testing.T) {
		isolateAgentHookHomes(t)
		installClaudeAgentFixture(t)
		_, err := runHookSetup(t, "install", "claude", "--contract=false")
		require.NoError(t, err)
		check := doctorAgent(t.Context(), "claude")
		require.Equal(t, "ok", string(check.Status), check.Summary)
		require.Equal(t, "Claude Code: Kata hooks are ready (contract supplied elsewhere)", check.Summary)
		require.Empty(t, check.Fix)
	})

	t.Run("missing contract without preference names contract hook and specific fix", func(t *testing.T) {
		isolateAgentHookHomes(t)
		installClaudeAgentFixture(t)
		_, err := runHookSetup(t, "install", "claude")
		require.NoError(t, err)
		_, err = runHookSetup(t, "uninstall", "claude", "--contract-only")
		require.NoError(t, err)
		check := doctorAgent(t.Context(), "claude")
		require.Equal(t, "warn", string(check.Status), check.Summary)
		require.Equal(t, "Claude Code: contract hook is not installed", check.Summary)
		require.Equal(t, "kata agent-hook install claude --contract-only", check.Fix)
	})
}

func TestDoctorAgentContractOnly(t *testing.T) {
	isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	status, err := checkAgentSetup(t.Context(), "claude")
	require.NoError(t, err)
	require.Equal(t, "missing", string(status.State))
	opts, err := agentSetupOptions("claude")
	require.NoError(t, err)
	_, err = runHookSetup(t, "install", "claude", "--executable", opts.Executable, "--contract-only")
	require.NoError(t, err)
	check := doctorAgent(t.Context(), "claude")
	require.Equal(t, "warn", string(check.Status), check.Summary)
	require.Equal(t, "Claude Code: attention hooks are not installed", check.Summary)
	require.Equal(t, "kata agent setup", check.Fix)
}

func TestDoctorAgentRepairsIneffectiveAttention(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	_, err := runAgentSetup(t, "claude")
	require.NoError(t, err)
	path := filepath.Join(home, "claude", "settings.json")
	doc := readAgentHookConfig(t, path)
	for _, event := range []string{"SessionStart", "SessionEnd"} {
		for _, group := range doc["hooks"].(map[string]any)[event].([]any) {
			if strings.Contains(fmt.Sprint(group), "attention-native") {
				group.(map[string]any)["if"] = "never-matches"
			}
		}
	}
	writeAgentHookConfig(t, path, doc)
	check := doctorAgent(t.Context(), "claude")
	require.Equal(t, "warn", string(check.Status), check.Summary)
	require.Equal(t, "Claude Code: Kata hooks need updating", check.Summary)
	require.Equal(t, "kata agent setup", check.Fix)
	_, err = runAgentSetup(t, "claude")
	require.NoError(t, err)
	check = doctorAgent(t.Context(), "claude")
	require.Equal(t, "ok", string(check.Status), check.Summary)
}

func TestDoctorAgentRemovedAfterSetup(t *testing.T) {
	isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	_, err := runAgentSetup(t, "claude")
	require.NoError(t, err)
	t.Setenv("PATH", t.TempDir())
	check := doctorAgent(t.Context(), "claude")
	require.Equal(t, "info", string(check.Status), check.Summary)
	require.Contains(t, check.Summary, "not installed")
}

func TestDoctorListsPiAndOpenCodeAndSkipsUnconfiguredPrimaryWarnings(t *testing.T) {
	t.Run("pi and opencode installed without claude or codex config", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("claude")), []byte("fixture"), 0o700)) //nolint:gosec // Executable fixture in a temporary directory.
		require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("codex")), []byte("fixture"), 0o700))  //nolint:gosec // Executable fixture in a temporary directory.
		t.Setenv("PATH", dir)

		_, err := runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "install", "opencode", "--api", "v2", "--executable", os.Args[0])
		require.NoError(t, err)

		report := collectDoctor(t.Context())
		checks := map[string]diagnostics.Check{}
		for _, check := range report.Checks {
			checks[check.ID] = check
		}
		require.Equal(t, diagnostics.StatusInfo, checks["agent.claude"].Status, checks["agent.claude"].Summary)
		require.Empty(t, checks["agent.claude"].Fix)
		require.Equal(t, diagnostics.StatusInfo, checks["agent.codex"].Status, checks["agent.codex"].Summary)
		require.Empty(t, checks["agent.codex"].Fix)
		require.Equal(t, diagnostics.StatusOK, checks["agent.pi"].Status, checks["agent.pi"].Summary)
		require.Contains(t, checks["agent.pi"].Summary, "Pi: Kata hooks are ready")
		require.Equal(t, diagnostics.StatusOK, checks["agent.opencode"].Status, checks["agent.opencode"].Summary)
		require.Contains(t, checks["agent.opencode"].Summary, "OpenCode: Kata hooks are ready")
		require.NoDirExists(t, filepath.Join(home, "codex"))
	})

	t.Run("configured claude still warns alongside installed pi", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		installClaudeAgentFixture(t)
		require.NoError(t, os.MkdirAll(filepath.Join(home, "claude"), 0o700))
		_, err := runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)

		report := collectDoctor(t.Context())
		checks := map[string]diagnostics.Check{}
		for _, check := range report.Checks {
			checks[check.ID] = check
		}
		require.Equal(t, diagnostics.StatusWarn, checks["agent.claude"].Status, checks["agent.claude"].Summary)
		require.Equal(t, "kata agent setup", checks["agent.claude"].Fix)
		require.Equal(t, diagnostics.StatusOK, checks["agent.pi"].Status, checks["agent.pi"].Summary)
	})

	t.Run("partial pi install warns with install command", func(t *testing.T) {
		isolateAgentHookHomes(t)
		t.Setenv("PATH", t.TempDir())
		_, err := runHookSetup(t, "install", "pi", "--contract-only", "--executable", os.Args[0])
		require.NoError(t, err)

		report := collectDoctor(t.Context())
		checks := map[string]diagnostics.Check{}
		for _, check := range report.Checks {
			checks[check.ID] = check
		}
		require.Equal(t, diagnostics.StatusInfo, checks["agent.claude"].Status, checks["agent.claude"].Summary)
		require.Contains(t, checks["agent.claude"].Summary, "not installed")
		require.Equal(t, diagnostics.StatusWarn, checks["agent.pi"].Status, checks["agent.pi"].Summary)
		require.Contains(t, checks["agent.pi"].Summary, "attention hooks are not installed")
		require.Equal(t, "kata agent-hook install pi", checks["agent.pi"].Fix)
	})

	t.Run("inactive or broken owned installations retain doctor diagnostics while unrelated configs stay omitted", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		t.Setenv("PATH", t.TempDir())

		// ZCode installed then disabled via hooks.enabled=false.
		_, err := runHookSetup(t, "install", "zcode", "--executable", os.Args[0])
		require.NoError(t, err)
		zcodePath := filepath.Join(home, ".zcode", "cli", "config.json")
		zcodeDoc := readAgentHookConfig(t, zcodePath)
		zcodeDoc["hooks"].(map[string]any)["enabled"] = false
		writeAgentHookConfig(t, zcodePath, zcodeDoc)

		// Droid installed then every hook handler disabled.
		_, err = runHookSetup(t, "install", "droid", "--executable", os.Args[0])
		require.NoError(t, err)
		droidPath := filepath.Join(home, ".factory", "hooks.json")
		droidDoc := readAgentHookConfig(t, droidPath)
		for _, rawGroups := range droidDoc {
			for _, rawGroup := range rawGroups.([]any) {
				for _, rawHandler := range rawGroup.(map[string]any)["hooks"].([]any) {
					rawHandler.(map[string]any)["enabled"] = false
				}
			}
		}
		writeAgentHookConfig(t, droidPath, droidDoc)

		// Pi installed then edited while keeping the Kata header.
		_, err = runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		piPath := filepath.Join(home, ".pi", "agent", "extensions", "kata.js")
		piBytes, err := os.ReadFile(piPath) //nolint:gosec // G304: isolated test home.
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(piPath, append(piBytes, []byte("\n// local edit\n")...), 0o600)) //nolint:gosec // G703: isolated test home under TempDir.

		// Muse installed with --managed-attention then its managed hooks file becomes malformed JSON.
		_, err = runHookSetup(t, "install", "muse", "--managed-attention", "--executable", os.Args[0])
		require.NoError(t, err)
		museManagedPath := filepath.Join(home, ".config", "muse", "kata-managed-hooks.json")
		require.NoError(t, os.WriteFile(museManagedPath, []byte("{invalid"), 0o600)) //nolint:gosec // G703: isolated test home under TempDir.

		// Unrelated malformed OpenCode config with no Kata plugin stays omitted.
		openCodeCfg := filepath.Join(home, ".config", "opencode", "opencode.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(openCodeCfg), 0o700))
		require.NoError(t, os.WriteFile(openCodeCfg, []byte("{invalid"), 0o600))

		report := collectDoctor(t.Context())
		checks := map[string]diagnostics.Check{}
		for _, check := range report.Checks {
			checks[check.ID] = check
		}
		require.Equal(t, diagnostics.StatusWarn, checks["agent.zcode"].Status, checks["agent.zcode"].Summary)
		require.Equal(t, "kata agent-hook install zcode", checks["agent.zcode"].Fix)
		require.Equal(t, diagnostics.StatusWarn, checks["agent.droid"].Status, checks["agent.droid"].Summary)
		require.Equal(t, "kata agent-hook install droid", checks["agent.droid"].Fix)
		require.Equal(t, diagnostics.StatusWarn, checks["agent.pi"].Status, checks["agent.pi"].Summary)
		require.Equal(t, "kata agent-hook status pi", checks["agent.pi"].Fix)
		require.Equal(t, diagnostics.StatusWarn, checks["agent.muse"].Status, checks["agent.muse"].Summary)
		require.Equal(t, "kata agent-hook status muse", checks["agent.muse"].Fix)
		_, hasOpenCode := checks["agent.opencode"]
		require.False(t, hasOpenCode, "unrelated malformed config without Kata hooks should stay omitted")

		// Replacing Pi's file with an unrelated user-authored extension omits agent.pi.
		require.NoError(t, os.WriteFile(piPath, []byte("// user-authored extension\n"), 0o600)) //nolint:gosec // G703: isolated test home under TempDir.
		afterReport := collectDoctor(t.Context())
		for _, check := range afterReport.Checks {
			require.NotEqual(t, "agent.pi", check.ID, "unrelated user-authored Pi script should stay omitted")
		}
	})
}
