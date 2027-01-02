package setupcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
)

type agentSetupReport struct {
	Rows []struct {
		Agent      string `json:"agent"`
		Piece      string `json:"piece"`
		AgentName  string `json:"agent_name"`
		State      string `json:"state"`
		Reason     string `json:"reason"`
		NextStep   string `json:"next_step"`
		ConfigPath string `json:"config_path"`
		HookCount  int    `json:"hook_count"`
	} `json:"rows"`
}

func runAgentSetup(t *testing.T, args ...string) (agentSetupReport, error) {
	t.Helper()
	out, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, append([]string{"agent", "setup", "--json"}, args...)...)
	var report agentSetupReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	return report, err
}

func readAgentHookConfig(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc
}

func writeAgentHookConfig(t *testing.T, path string, doc any) {
	t.Helper()
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, data, 0600))
}

func TestAgentSetupInstallsClaudeHooks(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"agent":"claude"`)
	require.Empty(t, stderr)
	path := filepath.Join(home, "claude", "settings.json")
	before, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	out, stderr, err = clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "claude")
	require.NoError(t, err)
	require.Contains(t, out, "Done.")
	require.Empty(t, stderr)
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupMCPClaude(t *testing.T) {
	home := isolateAgentHookHomes(t)
	fixtureDir := t.TempDir()
	realdaemon.InstallProgram(t, filepath.Join(fixtureDir, "claude"))
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(home, "claude", ".claude.json")
	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	require.NoFileExists(t, path)

	report, err = runAgentSetup(t, "--mcp", "--check", "claude")
	require.Error(t, err)
	require.Len(t, report.Rows, 2)
	require.Equal(t, "mcp kata", report.Rows[1].Piece)
	require.Equal(t, "missing", report.Rows[1].State)
	require.Equal(t, "kata agent setup --mcp claude", report.Rows[1].NextStep)
	require.NoFileExists(t, path)

	out, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--mcp", "--check", "claude")
	require.Error(t, err)
	require.Contains(t, out, "Run `kata agent setup --mcp --check claude` afterwards.")

	report, err = runAgentSetup(t, "--mcp", "claude")
	require.Error(t, err) // No Claude executable to confirm connectivity.
	require.Equal(t, "unknown", report.Rows[1].State)
	servers := readAgentHookConfig(t, path)["mcpServers"].(map[string]any)
	server := servers["kata"].(map[string]any)
	opts, err := agentSetupOptionsInWorkspace("claude", "")
	require.NoError(t, err)
	require.Equal(t, opts.Executable, server["command"])
	require.Equal(t, []any{"mcp", "serve"}, server["args"])
	require.NotContains(t, server, "env")

	t.Setenv("PATH", fixtureDir)
	t.Setenv("KATA_TEST_CLAUDE_MCP", "connected")
	report, err = runAgentSetup(t, "--mcp", "--check", "claude")
	require.NoError(t, err, "%+v", report.Rows)
	require.Equal(t, "ok", report.Rows[1].State)
	t.Setenv("KATA_TEST_CLAUDE_MCP", "failed")
	report, err = runAgentSetup(t, "--mcp", "--check", "claude")
	require.Error(t, err)
	require.Equal(t, "failed", report.Rows[1].State)
	require.Contains(t, report.Rows[1].Reason, "Failed to connect")
}

func TestAgentSetupMCPRepairsAndUnsupported(t *testing.T) {
	isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	report, err := runAgentSetup(t, "--mcp", "--check", "claude")
	require.Error(t, err)
	require.Equal(t, "kata agent setup --mcp claude", report.Rows[0].NextStep)
	require.Equal(t, report.Rows[0].NextStep, report.Rows[1].NextStep)
	_, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--mcp", "--check", "opencode")
	require.Error(t, err)
	require.Contains(t, stderr+err.Error(), "MCP")
}

func TestAgentSetupMCPWorkspaceAndAgentNames(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	other := t.TempDir()
	for _, extra := range [][]string{{}, {"--check"}} {
		args := append([]string{"agent", "setup", "--mcp", "--workspace", other, "claude"}, extra...)
		_, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, args...)
		require.Error(t, err)
		require.Contains(t, stderr+err.Error(), "run")
		require.Contains(t, stderr+err.Error(), "directory")
		require.NoFileExists(t, filepath.Join(home, "claude", "settings.json"))
		require.NoFileExists(t, filepath.Join(home, "claude", ".claude.json"))
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	report, err := runAgentSetup(t, "--mcp", "--check", "--workspace", cwd, " Claude ")
	require.Error(t, err) // Missing configuration, not invalid arguments.
	require.Len(t, report.Rows, 2)
	require.Equal(t, "claude", report.Rows[0].Agent)
}

func TestAgentSetupMCPEquivalentWorkspace(t *testing.T) {
	isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"), []byte("project = 'example'\n"), 0600))
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0700))
	t.Chdir(sub)
	for _, extra := range [][]string{{"--check"}, {}} {
		args := append([]string{"--mcp", "--workspace", root, "claude"}, extra...)
		report, _ := runAgentSetup(t, args...)
		require.Len(t, report.Rows, 2)
		require.Equal(t, "mcp kata", report.Rows[1].Piece)
	}
}

func TestAgentSetupMCPAutomaticUnsupported(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("agy")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	t.Setenv("PATH", dir)
	_, err := runHookSetup(t, "install", "antigravity", "--executable", os.Args[0])
	require.NoError(t, err)
	for _, mode := range []struct {
		name string
		args []string
	}{{"check", []string{"--check"}}, {"install", nil}} {
		for _, jsonOutput := range []bool{false, true} {
			name := mode.name + "/text"
			if jsonOutput {
				name = mode.name + "/json"
			}
			t.Run(name, func(t *testing.T) {
				args := append([]string{"agent", "setup", "--mcp"}, mode.args...)
				if jsonOutput {
					args = append(args, "--json")
				}
				out, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, args...)
				require.Error(t, err)
				if jsonOutput {
					var report agentSetupReport
					require.NoError(t, json.Unmarshal([]byte(out), &report), out)
					require.Len(t, report.Rows, 2)
					require.Equal(t, "hooks", report.Rows[0].Piece)
					require.Equal(t, "ok", report.Rows[0].State)
					require.Equal(t, "agy", report.Rows[1].Agent)
					require.Equal(t, "mcp kata", report.Rows[1].Piece)
					require.NotEqual(t, "ok", report.Rows[1].State)
					require.Contains(t, report.Rows[1].Reason, "MCP")
					require.Contains(t, report.Rows[1].NextStep, "Claude Code or Codex")
				} else {
					require.Contains(t, out, "hooks")
					require.Contains(t, out, "mcp kata")
					require.Contains(t, out, "MCP")
					require.Contains(t, out, "Claude Code or Codex")
					require.Contains(t, out, "Attention needed")
					require.NotContains(t, out, "Done.")
				}
			})
		}
	}
}

func TestAgentSetupMCPLock(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", ".claude.json")
	lockPath, err := nativeAgentHookLockPath(path)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0700))
	lock := flock.New(lockPath)
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	items, err := agentSetupItemsWithWarnings("claude", "", true, nil)
	require.NoError(t, err)
	_, err = items[1].Check(t.Context())
	require.NoError(t, err)
	require.NoFileExists(t, path)
	require.Error(t, items[1].Install(t.Context()))
	require.NoFileExists(t, path)
}

func TestAgentSetupMCPSymlink(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", ".claude.json")
	target := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0600))
	require.NoError(t, os.Symlink(target, path))
	items, err := agentSetupItemsWithWarnings("claude", "", true, nil)
	require.NoError(t, err)
	require.NoError(t, items[1].Install(t.Context()))
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	require.Contains(t, readAgentHookConfig(t, target), "mcpServers")
}

func TestAgentSetupMCPCodexForeign(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(home, "codex", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	data := []byte("[mcp_servers.kata]\ncommand = 'other'\n")
	require.NoError(t, os.WriteFile(path, data, 0600))
	report, err := runAgentSetup(t, "--mcp", "codex")
	require.Error(t, err)
	require.Equal(t, "foreign", report.Rows[1].State)
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, data, after)
}

func TestAgentSetupMCPForeign(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(home, "claude", ".claude.json")
	foreign := map[string]any{"mcpServers": map[string]any{"kata": map[string]any{"command": "other"}}}
	writeAgentHookConfig(t, path, foreign)
	report, err := runAgentSetup(t, "--mcp", "claude")
	require.Error(t, err)
	require.Len(t, report.Rows, 2)
	require.Equal(t, "foreign", report.Rows[1].State)
	require.Contains(t, report.Rows[1].NextStep, "then run kata agent setup --mcp claude")
	require.Equal(t, foreign, readAgentHookConfig(t, path))
}

func TestAgentSetupMCPCodex(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Chdir(home)
	t.Setenv("KATA_HOME", "moved")
	names := []string{"KATA_DSN", "KATA_DB", "KATA_SERVER", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE", "KATA_ALLOW_INSECURE", "KATA_TRUST_PRIVATE_NETWORK", "KATA_POSTGRES_SCHEMA", "KATA_POSTGRES_SCHEMA_MODE", "KATA_POSTGRES_SCHEMA_OWNER", "KATA_POSTGRES_ALLOW_INSECURE"}
	for _, name := range names {
		t.Setenv(name, "private-"+name)
	}
	installCodexAgentFixture(t, "normal")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	for _, args := range [][]string{{"--mcp", "codex"}, {"--check", "--mcp", "codex"}} {
		report, err := runAgentSetup(t, args...)
		require.NoError(t, err, "%+v", report.Rows)
		require.Len(t, report.Rows, 2)
		require.Equal(t, "mcp kata", report.Rows[1].Piece)
		require.Equal(t, "ok", report.Rows[1].State)
	}
	var cfg struct {
		Servers map[string]struct {
			Command string
			Args    []string
			Env     map[string]string
			EnvVars []string `toml:"env_vars"`
		} `toml:"mcp_servers"`
	}
	data, err := os.ReadFile(filepath.Join(home, "codex", "config.toml")) //nolint:gosec // Isolated test home.
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-")
	_, err = toml.Decode(string(data), &cfg)
	require.NoError(t, err)
	require.ElementsMatch(t, names, cfg.Servers["kata"].EnvVars)
	opts, err := agentSetupOptionsInWorkspace("codex", "")
	require.NoError(t, err)
	require.Equal(t, opts.Executable, cfg.Servers["kata"].Command)
	require.Equal(t, []string{"mcp", "serve"}, cfg.Servers["kata"].Args)
	resolvedHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"KATA_HOME": filepath.Join(resolvedHome, "moved")}, cfg.Servers["kata"].Env)
	t.Setenv("KATA_TEST_CODEX_AGENT", "mcp-failure")
	report, err := runAgentSetup(t, "--check", "--mcp", "codex")
	require.Error(t, err)
	require.Equal(t, "failed", report.Rows[1].State)
	require.Contains(t, report.Rows[1].Reason, "MCP startup failed")
}

func TestAgentSetupMCPCodexWindowsHome(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path semantics")
	}
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	drive := filepath.VolumeName(cwd)
	for home, want := range map[string]string{
		`\data\kata`:   drive + `\data\kata`,
		drive + "data": filepath.Join(cwd, "data"),
	} {
		got, err := codexMCPHome(home)
		require.NoError(t, err)
		assert.Equal(t, want, got, home)
	}
}

func TestAgentSetupMCPCodexHomeSymlink(t *testing.T) {
	for _, kind := range []string{"absolute", "relative"} {
		t.Run(kind, func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			cwd, err := filepath.EvalSymlinks(home)
			require.NoError(t, err)
			if err := os.Symlink(home, filepath.Join(home, "alias")); err != nil {
				t.Skipf("directory symlink unavailable: %v", err)
			}
			t.Chdir(filepath.Join(home, "alias"))
			want := filepath.Join(cwd, "alias", "moved")
			if kind == "absolute" {
				t.Setenv("KATA_HOME", want)
			} else {
				t.Setenv("KATA_HOME", filepath.Join("alias", "moved"))
			}
			installCodexAgentFixture(t, "normal")
			t.Setenv("TEST_HOOK_TRUST", "trusted")
			report, err := runAgentSetup(t, "--mcp", "codex")
			require.NoError(t, err, report.Rows)
			var cfg struct {
				Servers map[string]struct{ Env map[string]string } `toml:"mcp_servers"`
			}
			_, err = toml.DecodeFile(filepath.Join(home, "codex", "config.toml"), &cfg)
			require.NoError(t, err)
			require.Equal(t, want, cfg.Servers["kata"].Env["KATA_HOME"])
		})
	}
}

func TestAgentSetupKeepsLegacyOwnershipMarkers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked map[agentHookKind]bool
	}{
		{"all hooks marked", map[agentHookKind]bool{contractHook: true, attentionStartHook: true, attentionEndHook: true}},
		{"contract only marked", map[agentHookKind]bool{contractHook: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("claude")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
			running, err := filepath.Abs(os.Args[0])
			require.NoError(t, err)
			if err := os.Symlink(running, filepath.Join(dir, executableName("kata"))); err != nil {
				t.Skipf("stable executable alias is unavailable: %v", err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			path := filepath.Join(home, "claude", "settings.json")
			executable, _, err := resolveAgentHookExecutable("", defaultAgentHookExecutableEnv())
			require.NoError(t, err)
			opts := nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: executable}
			for _, kind := range []agentHookKind{contractHook, attentionStartHook, attentionEndHook} {
				if tc.marked[kind] {
					opts.OwnershipMarkers = map[agentHookKind]agentHookOwnership{kind: {Required: true}}
				} else {
					opts.OwnershipMarkers = nil
				}
				_, err := agenthook.Install(agenthook.AgentClaude, kitAgentHookRegistration(opts, kind))
				require.NoError(t, err)
			}
			before, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
			require.NoError(t, err)

			out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "claude", "--check")
			require.NoError(t, err, stderr, out)
			afterCheck, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
			require.NoError(t, err)
			require.Equal(t, before, afterCheck)

			_, err = runAgentSetup(t, "claude")
			require.NoError(t, err)
			afterSetup, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
			require.NoError(t, err)
			require.Equal(t, before, afterSetup)
		})
	}
}

func TestAgentSetupAndAgentHookInstallKeepCodexHooks(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "trusted")
	dir := t.TempDir()
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, filepath.Join(dir, executableName("kata"))); err != nil {
		t.Skipf("stable executable alias is unavailable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_HOOK_TRUST", "trusted")

	report, err := runAgentSetup(t, "codex")
	require.NoError(t, err, report.Rows)
	path := filepath.Join(home, "codex", "hooks.json")
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)

	for _, name := range []string{"Kata instructions", "Kata session start", "Kata session end"} {
		require.Contains(t, string(before), name)
	}
	before = []byte(strings.Replace(string(before), "Kata instructions", "My instructions", 1))
	require.NoError(t, os.WriteFile(path, before, 0o600)) //nolint:gosec // G703: the hook fixture stays inside the isolated test home.
	report, err = runAgentSetup(t, "codex", "--check")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent-hook", "install", "codex")
	require.NoError(t, err, stderr)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Contains(t, out, "unchanged")
}

func TestAgentSetupAcceptsPortableCodexHooks(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "trusted")
	dir := t.TempDir()
	running, err := os.Executable()
	require.NoError(t, err)
	name := executableName("kata")
	if err := os.Symlink(running, filepath.Join(dir, name)); err != nil {
		t.Skipf("stable executable alias is unavailable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	_, err = runHookSetup(t, "install", "codex", "--executable", name)
	require.NoError(t, err)
	path := filepath.Join(home, "codex", "hooks.json")
	// Simulate the same config synced to this machine without Kit's local
	// ownership record, as happens when a separate configurator writes it.
	if err := os.Remove(filepath.Join(filepath.Dir(path), ".hooks.json.agenthook")); !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	before, err := os.ReadFile(path) //nolint:gosec // Hook fixture under TempDir.
	require.NoError(t, err)

	report, err := runAgentSetup(t, "codex", "--check")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	check := doctorAgent(t.Context(), "codex")
	require.Equal(t, "ok", string(check.Status), check.Summary)

	report, err = runAgentSetup(t, "codex")
	require.NoError(t, err, report.Rows)
	after, err := os.ReadFile(path) //nolint:gosec // Hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupCheckDoesNotInstall(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", "settings.json")
	data := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"foreign-contract-check"}]}]}}`
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	out, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "claude", "--check")
	require.Error(t, err)
	require.Contains(t, out, "missing")
	require.Contains(t, out, "kata agent setup")
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, data, string(after))
}

func TestAgentSetupNoDetectedAgent(t *testing.T) {
	isolateAgentHookHomes(t)
	t.Setenv("PATH", t.TempDir())
	_, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--check")
	require.ErrorContains(t, err, "no supported agent found")
}

func TestAgentSetupDetectsAndInstallsOhMyPi(t *testing.T) {
	home := isolateAgentHookHomes(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("omp")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	t.Setenv("PATH", dir)
	path := filepath.Join(home, ".omp", "agent", "extensions", "kata-omp.js")

	missing, err := runAgentSetup(t, "--check")
	require.Error(t, err)
	require.Len(t, missing.Rows, 1)
	require.Equal(t, "missing", missing.Rows[0].State)
	require.Equal(t, "kata agent-hook install omp", missing.Rows[0].NextStep)
	require.NoFileExists(t, path)

	report, err := runAgentSetup(t)
	require.NoError(t, err, report.Rows)
	require.Len(t, report.Rows, 1)
	require.Equal(t, "omp", report.Rows[0].Agent)
	require.Equal(t, "oh-my-pi", report.Rows[0].AgentName)
	require.Equal(t, "ok", report.Rows[0].State)
	require.Equal(t, path, report.Rows[0].ConfigPath)
	data, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	meta, err := parseOmpAgentHookMetadata(data)
	require.NoError(t, err)
	require.True(t, meta.Contract)
	require.True(t, meta.Attention)

	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "omp")
	require.NoError(t, err, out)
	require.Empty(t, stderr, "an installed adapter repeated its setup warnings")
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, data, after)
}

func TestAgentSetupPreservesPortableNativeExecutable(t *testing.T) {
	home := isolateAgentHookHomes(t)
	opencode, _ := installOpenCodeVersionFixture(t, `printf '2.0.0\n'`)
	running, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(running, filepath.Join(filepath.Dir(opencode), "kata")))
	for agent, path := range map[string]string{
		"omp":      ".omp/agent/extensions/kata-omp.js",
		"opencode": ".config/opencode/plugins/kata-user/index.js",
	} {
		t.Run(agent, func(t *testing.T) {
			_, err := runHookSetup(t, "install", agent, "--executable", "kata")
			require.NoError(t, err)
			path = filepath.Join(home, path)
			before, err := os.ReadFile(path) //nolint:gosec // Generated adapter under the isolated home.
			require.NoError(t, err)
			report, err := runAgentSetup(t, agent)
			require.NoError(t, err, report.Rows)
			after, err := os.ReadFile(path) //nolint:gosec // Same adapter after setup.
			require.NoError(t, err)
			require.Equal(t, string(before), string(after))
		})
	}
}

func TestAgentSetupRepairsMovedOmpExecutable(t *testing.T) {
	home := isolateAgentHookHomes(t)
	stale := filepath.Join(t.TempDir(), executableName("kata"))
	require.NoError(t, os.WriteFile(stale, []byte("fixture"), 0o700)) //nolint:gosec // Executable fixture in a temporary directory.
	_, err := runHookSetup(t, "install", "omp", "--executable", stale)
	require.NoError(t, err)
	require.NoError(t, os.Remove(stale))

	report, err := runAgentSetup(t, "omp")
	require.NoError(t, err, report.Rows)
	data, err := os.ReadFile(filepath.Join(home, ".omp", "agent", "extensions", "kata-omp.js")) //nolint:gosec // Owned extension in an isolated home.
	require.NoError(t, err)
	meta, err := parseOmpAgentHookMetadata(data)
	require.NoError(t, err)
	require.True(t, sameAgentHookFile(meta.Executable, os.Args[0]), "adapter still points to %s", meta.Executable)
}

func TestAgentSetupRepairsMissingOpenCodeManifest(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installOpenCodeVersionFixture(t, `printf '2.0.0\n'`)
	report, err := runAgentSetup(t, "opencode")
	require.NoError(t, err, report.Rows)
	path := filepath.Join(home, ".config", "opencode", "plugins", "kata-user", "package.json")
	original, err := os.ReadFile(path) //nolint:gosec // Owned manifest in an isolated home.
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))

	report, err = runAgentSetup(t, "opencode")
	require.NoError(t, err, report.Rows)
	restored, err := os.ReadFile(path) //nolint:gosec // Owned manifest in an isolated home.
	require.NoError(t, err)
	require.Equal(t, original, restored)
}

func TestAgentSetupDetectsAndInstallsOpenCode(t *testing.T) {
	home := isolateAgentHookHomes(t)
	opencode, _ := installOpenCodeVersionFixture(t, `printf '1.0.154\n'`)
	t.Setenv("PATH", filepath.Dir(opencode))

	report, err := runAgentSetup(t)
	require.NoError(t, err, report.Rows)
	require.Len(t, report.Rows, 1)
	require.Equal(t, "OpenCode", report.Rows[0].AgentName)
	require.Equal(t, "ok", report.Rows[0].State)
	data, err := os.ReadFile(filepath.Join(home, ".config", "opencode", "plugin", "kata-user.js")) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	meta, err := parsePluginAgentHookMetadata(data)
	require.NoError(t, err)
	require.Equal(t, "v1", meta.API)
	require.True(t, meta.Contract)
	require.True(t, meta.Attention)
}

func TestAgentSetupRejectsOpenCodeRuntimeThatOutgrewOwnedPlugin(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installOpenCodeVersionFixture(t, `printf '%s\n' "$KATA_HOOK_TEST_VERSION"`)
	t.Setenv("KATA_HOOK_TEST_VERSION", "1.0.154")
	report, err := runAgentSetup(t, "opencode")
	require.NoError(t, err, report.Rows)
	path := filepath.Join(home, ".config", "opencode", "plugin", "kata-user.js")
	before, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)

	// Upgrading OpenCode to v2 leaves a v1 plugin that reads as configured
	// offline; setup must refuse it as direct installation does.
	t.Setenv("KATA_HOOK_TEST_VERSION", "2.0.0")
	report, err = runAgentSetup(t, "opencode")
	require.Error(t, err)
	require.Equal(t, "failed", report.Rows[0].State)
	require.Contains(t, report.Rows[0].Reason, "conflicting")
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoDirExists(t, filepath.Join(home, ".config", "opencode", "plugins"))
}

func TestAgentSetupOfflineAndUnknownAgentsDoNotInstall(t *testing.T) {
	home := isolateAgentHookHomes(t)
	report, err := runAgentSetup(t, "gemini", "unknown-agent")
	require.Error(t, err)
	require.Len(t, report.Rows, 2)
	require.Equal(t, "missing", report.Rows[0].State)
	require.Equal(t, "kata agent-hook install gemini", report.Rows[0].NextStep)
	require.Equal(t, "unknown", report.Rows[1].State)
	require.Equal(t, "kata agent-hook status", report.Rows[1].NextStep)
	require.NoFileExists(t, filepath.Join(home, "gemini", ".gemini", "settings.json"))
	require.NoFileExists(t, filepath.Join(home, "gemini", ".gemini", "config", "hooks.json"))
}

func TestAgentSetupCodexTrustAndDeadlines(t *testing.T) {
	isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "normal")
	t.Setenv("TEST_HOOK_TRUST", "untrusted")
	report, err := runAgentSetup(t, "codex")
	require.Error(t, err)
	require.Equal(t, "untrusted", report.Rows[0].State)
	require.Equal(t, 3, report.Rows[0].HookCount)
	t.Setenv("TEST_HOOK_TRUST", "one-modified")
	status, err := checkAgentSetup(t.Context(), "codex")
	require.NoError(t, err)
	require.Equal(t, "modified", string(status.State))
	require.Equal(t, 1, status.HookCount)
	require.Contains(t, status.NextStep, "/hooks")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	t.Setenv("KATA_TEST_CODEX_AGENT", "hang")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) //nolint:kennlint // deadlinetest: this Codex never answers, so only the deadline can end the check
	defer cancel()
	status, err = checkAgentSetup(ctx, "codex")
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.Contains(t, status.Reason, "deadline exceeded")
}

// The first start of Codex can take longer than kata waits for other agents. Kit
// limits a Codex check itself, so kata must not add a shorter limit.
func TestAgentSetupTimeLimitPerAgent(t *testing.T) {
	isolateAgentHookHomes(t)
	for _, tc := range []struct {
		agent   string
		expires bool
	}{{"codex", false}, {"claude", true}} {
		t.Run(tc.agent, func(t *testing.T) {
			saved := checkAgentHook
			t.Cleanup(func() { checkAgentHook = saved })
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				checkAgentHook = func(ctx context.Context, _ agenthook.Agent, _ agenthook.InstallOptions) (agenthook.CheckResult, error) {
					calls++
					time.Sleep(20 * time.Second)
					assert.Equal(t, tc.expires, ctx.Err() != nil)
					return agenthook.CheckResult{State: agenthook.CheckOK}, nil
				}
				_, err := checkAgentSetup(t.Context(), tc.agent)
				require.NoError(t, err)
				require.Positive(t, calls)
			})
		})
	}
}

func TestAgentSetupMovedExecutableGuidance(t *testing.T) {
	isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	old := filepath.Join(t.TempDir(), executableName("kata"))
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, old); err != nil {
		t.Skipf("executable alias is unavailable: %v", err)
	}
	newDir := t.TempDir()
	require.NoError(t, os.Symlink(running, filepath.Join(newDir, executableName("kata"))))
	t.Setenv("PATH", newDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, err = runHookSetup(t, "install", "claude", "--executable", old)
	require.NoError(t, err)
	require.NoError(t, os.Remove(old))

	report, err := runAgentSetup(t, "claude", "--check")
	require.Error(t, err)
	require.Equal(t, "outdated", report.Rows[0].State)
	require.Equal(t, "kata agent setup", report.Rows[0].NextStep)
	check := doctorAgent(t.Context(), "claude")
	require.Equal(t, "warn", string(check.Status), check.Summary)
	require.Equal(t, "kata agent setup", check.Fix)

	report, err = runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
}

func TestAgentSetupDetectedMCPKeepsMCPInOutdatedNextStep(t *testing.T) {
	isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	fixturePath := os.Getenv("PATH")
	old := filepath.Join(t.TempDir(), executableName("kata"))
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, old); err != nil {
		t.Skipf("executable alias is unavailable: %v", err)
	}
	newDir := t.TempDir()
	require.NoError(t, os.Symlink(running, filepath.Join(newDir, executableName("kata"))))
	t.Setenv("PATH", newDir+string(os.PathListSeparator)+fixturePath)
	_, err = runHookSetup(t, "install", "claude", "--executable", old)
	require.NoError(t, err)
	require.NoError(t, os.Remove(old))

	report, err := runAgentSetup(t, "--mcp", "--check")
	require.Error(t, err)
	require.Len(t, report.Rows, 2)
	require.Equal(t, "claude", report.Rows[0].Agent)
	require.Equal(t, "outdated", report.Rows[0].State)
	require.Equal(t, "kata agent setup --mcp", report.Rows[0].NextStep)
}

func TestAgentSetupKeepsTrustedForeignCodexHook(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "trusted")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	report, err := runAgentSetup(t, "codex")
	require.NoError(t, err, report.Rows)
	path := filepath.Join(home, "codex", "hooks.json")
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	foreign := map[string]any{"matcher": "resume", "hooks": []any{map[string]any{"type": "command", "command": "foreign-hook"}}}
	hooks["SessionStart"] = append(groups, foreign)
	writeAgentHookConfig(t, path, doc)
	before, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)

	_, err = runAgentSetup(t, "codex")
	require.NoError(t, err)
	after, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	require.Equal(t, before, after)
	afterDoc := readAgentHookConfig(t, path)
	afterGroups := afterDoc["hooks"].(map[string]any)["SessionStart"].([]any)
	require.Equal(t, foreign, afterGroups[len(afterGroups)-1])
}

func TestAgentSetupPreservesCustomHookContainingSetupMarker(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	path := filepath.Join(home, "claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "kata agent-hook contract claude --source prompt.txt"}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})

	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	doc := readAgentHookConfig(t, path)
	groups := doc["hooks"].(map[string]any)["SessionStart"].([]any)
	var commands []any
	for _, raw := range groups {
		group := raw.(map[string]any)
		commands = append(commands, group["hooks"].([]any)...)
	}
	require.Contains(t, commands, foreign)
}

func TestAgentSetupWithBareExecutableKeepsCustomClaudeHook(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	dir := t.TempDir()
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, filepath.Join(dir, executableName("kata"))); err != nil {
		t.Skipf("stable executable alias is unavailable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(home, "claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "kata agent-hook contract claude --source prompt.txt"}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})

	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	require.Len(t, entries, 4)
	var preserved bool
	for _, entry := range entries {
		if entry.Fields["command"] == foreign["command"] {
			preserved = true
		}
	}
	require.True(t, preserved)

	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent-hook", "install", "claude")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "unchanged")
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupPreservesClaudeExecArgsContainingContractMarker(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	dir := t.TempDir()
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, filepath.Join(dir, executableName("kata"))); err != nil {
		t.Skipf("stable executable alias is unavailable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(home, "claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "example-tool", "args": []any{"contract"}}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})

	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	var preserved bool
	for _, entry := range entries {
		if entry.Fields["command"] == foreign["command"] {
			require.Equal(t, foreign["args"], entry.Fields["args"])
			preserved = true
		}
	}
	require.True(t, preserved)
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent-hook", "install", "claude")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "unchanged")
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupPreservesCustomHookMatchingSourceMarker(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	dir := t.TempDir()
	running, err := filepath.Abs(os.Args[0])
	require.NoError(t, err)
	if err := os.Symlink(running, filepath.Join(dir, executableName("kata"))); err != nil {
		t.Skipf("stable executable alias is unavailable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(home, "claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "env FOO=bar kata agent-hook contract claude --source kata-agent-contract-hook"}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})

	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	var preserved bool
	for _, entry := range entries {
		if entry.Fields["command"] == foreign["command"] {
			preserved = true
		}
	}
	require.True(t, preserved)
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	out, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent-hook", "install", "claude")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "unchanged")
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupUsesSourceMarkerWhenExecutablePathContainsContract(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", "settings.json")
	dir := filepath.Join(t.TempDir(), "contracts")
	require.NoError(t, os.MkdirAll(dir, 0700))
	executable := filepath.Join(dir, executableName("kata"))
	require.NoError(t, os.WriteFile(executable, []byte("fixture"), 0700)) //nolint:gosec // Executable fixture lives under TempDir.
	workspace := t.TempDir()
	opts := nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: executable, Contract: true, Attention: true}
	opts.OwnershipMarkers = agentHookConfigOwnershipMarkers(agenthook.AgentClaude, path, executable)
	plan, err := planKitAgentHooks(opts, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	status, err := checkAgentSetupWithOptions(t.Context(), "claude", workspace, opts, []agentHookKind{contractHook, attentionStartHook, attentionEndHook})
	require.NoError(t, err)
	require.Equal(t, "ok", string(status.State), status.Reason)
	require.Equal(t, 3, status.HookCount)
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	plan, err = planKitAgentHooks(opts, false)
	require.NoError(t, err)
	changed, err := publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	require.False(t, changed)
	status, err = checkAgentSetupWithOptions(t.Context(), "claude", workspace, opts, []agentHookKind{contractHook, attentionStartHook, attentionEndHook})
	require.NoError(t, err)
	require.Equal(t, "ok", string(status.State), status.Reason)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated hook fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentSetupWarnsWhenCodexHookPositionsShift(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installCodexAgentFixture(t, "trusted")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	report, err := runAgentSetup(t, "codex")
	require.NoError(t, err, report.Rows)

	path := filepath.Join(home, "codex", "hooks.json")
	data, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	entries, err := parseAgentHookEntries(agenthook.AgentCodex, data)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	for _, entry := range entries {
		if entry.Kind == contractHook && entry.GroupIndex >= 0 {
			groups[entry.GroupIndex].(map[string]any)["if"] = "condition"
			break
		}
	}
	groups = append(groups, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "foreign-hook"}}})
	hooks["SessionStart"] = groups
	writeAgentHookConfig(t, path, doc)

	_, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "codex")
	require.NoError(t, err)
	require.Contains(t, stderr, "Codex will ask to re-trust shifted hooks; open Codex and run /hooks.")
}

func TestAgentSetupMovesHookOutOfForeignManagedGroup(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	report, err := runAgentSetup(t, "claude")
	require.NoError(t, err, report.Rows)

	path := filepath.Join(home, "claude", "settings.json")
	data, err := os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	entries, err := parseAgentHookEntries(agenthook.AgentClaude, data)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	groups := doc["hooks"].(map[string]any)["SessionStart"].([]any)
	sibling := map[string]any{"type": "command", "command": "other-hook"}
	for _, entry := range entries {
		if entry.Kind == contractHook {
			group := groups[entry.GroupIndex].(map[string]any)
			group["_managedBy"] = "other-manager"
			group["hooks"] = append(group["hooks"].([]any), sibling)
			break
		}
	}
	writeAgentHookConfig(t, path, doc)

	report, err = runAgentSetup(t, "claude", "--check")
	require.Error(t, err)
	require.Equal(t, "foreign", report.Rows[0].State)
	require.Contains(t, report.Rows[0].Reason, "other-manager")
	require.Contains(t, report.Rows[0].NextStep, "--replace")
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent-hook", "install", "claude", "--replace", "--executable", os.Args[0])
	require.NoError(t, err)
	doc = readAgentHookConfig(t, path)
	groups = doc["hooks"].(map[string]any)["SessionStart"].([]any)
	var tagged, untagged bool
	for _, raw := range groups {
		group := raw.(map[string]any)
		if group["_managedBy"] == "other-manager" {
			require.Equal(t, []any{sibling}, group["hooks"])
			tagged = true
		}
	}
	data, err = os.ReadFile(path) //nolint:gosec // Path is under the isolated test home.
	require.NoError(t, err)
	entries, err = parseAgentHookEntries(agenthook.AgentClaude, data)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Kind == contractHook {
			require.NotContains(t, entry.GroupFields, "_managedBy")
			untagged = true
		}
	}
	require.True(t, tagged)
	require.True(t, untagged)
}

func TestAgentSetupExplicitMixedProfiles(t *testing.T) {
	home := isolateAgentHookHomes(t)
	report, err := runAgentSetup(t, "antigravity", "gemini", "unknown-agent", "claude")
	require.Error(t, err)
	require.Len(t, report.Rows, 4)
	for i, agent := range []string{"antigravity", "gemini", "unknown-agent", "claude"} {
		require.Equal(t, agent, report.Rows[i].Agent)
	}
	require.Equal(t, "missing", report.Rows[0].State)
	require.Equal(t, "kata agent-hook install antigravity", report.Rows[0].NextStep)
	require.Equal(t, "missing", report.Rows[1].State)
	require.Equal(t, "kata agent-hook install gemini", report.Rows[1].NextStep)
	require.Equal(t, "unknown", report.Rows[2].State)
	require.Equal(t, "kata agent-hook status", report.Rows[2].NextStep)
	require.FileExists(t, filepath.Join(home, "claude", "settings.json"))
	require.NoFileExists(t, filepath.Join(home, "gemini", ".gemini", "settings.json"))
}

func TestAgentSetupInvalidConfigUsesKitRecoveryGuidance(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	path := filepath.Join(home, "claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("{invalid"), 0600))
	report, err := runAgentSetup(t, "claude", "--check")
	require.Error(t, err)
	require.Equal(t, "unknown", report.Rows[0].State)
	require.Equal(t, "Correct the agent hook config", report.Rows[0].NextStep)
	require.NoError(t, os.Remove(path))
	retry, err := runAgentSetup(t, "claude")
	require.NoError(t, err)
	require.Len(t, retry.Rows, 1)
	require.Equal(t, "claude", retry.Rows[0].Agent)
}

func TestAgentSetupAttentionOnlyPreferenceForClaudeAndCodex(t *testing.T) {
	t.Run("claude install --contract=false passes check and setup does not re-add contract", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		installClaudeAgentFixture(t)
		_, err := runHookSetup(t, "install", "claude", "--contract=false")
		require.NoError(t, err)

		report, err := runAgentSetup(t, "--check", "claude")
		require.NoError(t, err)
		require.Len(t, report.Rows, 1)
		require.Equal(t, "ok", report.Rows[0].State)
		require.Equal(t, 2, report.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere", report.Rows[0].Reason)

		textOut, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--check", "claude")
		require.NoError(t, err)
		require.Empty(t, stderr)
		require.Contains(t, textOut, "2 hooks in ")
		require.Contains(t, textOut, "(contract supplied elsewhere)")
		require.Contains(t, textOut, "Done.")

		path := filepath.Join(home, "claude", "settings.json")
		before, err := os.ReadFile(path) //nolint:gosec // G304: isolated test home.
		require.NoError(t, err)

		setupReport, err := runAgentSetup(t, "claude")
		require.NoError(t, err)
		require.Equal(t, "ok", setupReport.Rows[0].State)
		require.Equal(t, 2, setupReport.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere", setupReport.Rows[0].Reason)

		after, err := os.ReadFile(path) //nolint:gosec // G304: isolated test home.
		require.NoError(t, err)
		require.Equal(t, before, after)
	})

	t.Run("manual config.toml installs only attention hooks on agent setup", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		installClaudeAgentFixture(t)
		cfgPath, err := config.DaemonConfigPath()
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o700))
		require.NoError(t, os.WriteFile(cfgPath, []byte("[agent_hooks.claude]\ncontract = false\n"), 0o600))

		missing, err := runAgentSetup(t, "--check", "claude")
		require.Error(t, err)
		require.Equal(t, "missing", missing.Rows[0].State)
		require.Equal(t, "attention hooks are not installed", missing.Rows[0].Reason)
		require.Equal(t, "kata agent setup", missing.Rows[0].NextStep)

		installed, err := runAgentSetup(t, "claude")
		require.NoError(t, err)
		require.Equal(t, "ok", installed.Rows[0].State)
		require.Equal(t, 2, installed.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere", installed.Rows[0].Reason)

		entries, err := inspectAgentHookEntries(agenthook.AgentClaude, filepath.Join(home, "claude", "settings.json"))
		require.NoError(t, err)
		contract, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
		require.False(t, contract)
		require.True(t, start)
		require.True(t, end)
	})

	t.Run("codex install --contract=false passes check when trusted and keeps 2 hooks", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		installCodexAgentFixture(t, "trusted")
		t.Setenv("TEST_HOOK_TRUST", "trusted")
		_, err := runHookSetup(t, "install", "codex", "--contract=false")
		require.NoError(t, err)

		report, err := runAgentSetup(t, "--check", "codex")
		require.NoError(t, err)
		require.Equal(t, "ok", report.Rows[0].State)
		require.Equal(t, 2, report.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere", report.Rows[0].Reason)

		path := filepath.Join(home, "codex", "hooks.json")
		before, err := os.ReadFile(path) //nolint:gosec // G304: isolated test home.
		require.NoError(t, err)
		_, err = runAgentSetup(t, "codex")
		require.NoError(t, err)
		after, err := os.ReadFile(path) //nolint:gosec // G304: isolated test home.
		require.NoError(t, err)
		require.Equal(t, before, after)

		t.Setenv("TEST_HOOK_TRUST", "untrusted")
		untrusted, err := runAgentSetup(t, "--check", "codex")
		require.Error(t, err)
		require.Equal(t, "untrusted", untrusted.Rows[0].State)
		require.Equal(t, 2, untrusted.Rows[0].HookCount)
	})
}

func TestAgentSetupCheckNamesAbsentContractHook(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			isolateAgentHookHomes(t)
			if agent == "claude" {
				installClaudeAgentFixture(t)
			} else {
				installCodexAgentFixture(t, "trusted")
				t.Setenv("TEST_HOOK_TRUST", "trusted")
			}
			_, err := runHookSetup(t, "install", agent)
			require.NoError(t, err)
			_, err = runHookSetup(t, "uninstall", agent, "--contract-only")
			require.NoError(t, err)

			report, err := runAgentSetup(t, "--check", agent)
			require.Error(t, err)
			require.Len(t, report.Rows, 1)
			require.Equal(t, "outdated", report.Rows[0].State)
			require.Equal(t, 2, report.Rows[0].HookCount)
			require.Equal(t, "contract hook is not installed", report.Rows[0].Reason)
			require.Equal(t, "kata agent-hook install "+agent+" --contract-only", report.Rows[0].NextStep)

			textOut, _, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--check", agent)
			require.Error(t, err)
			require.Contains(t, textOut, "2 hooks: contract hook is not installed: kata agent-hook install "+agent+" --contract-only")
			require.NotContains(t, textOut, "; kata agent setup")

			// Following the suggested next step makes readiness pass.
			_, err = runHookSetup(t, "install", agent, "--contract-only")
			require.NoError(t, err)
			okReport, err := runAgentSetup(t, "--check", agent)
			require.NoError(t, err)
			require.Equal(t, "ok", okReport.Rows[0].State)
			require.Equal(t, 3, okReport.Rows[0].HookCount)
			require.Empty(t, okReport.Rows[0].Reason)
		})
	}
}

func TestAgentSetupCheckPiAndOpenCode(t *testing.T) {
	t.Run("missing before install and ok after install", func(t *testing.T) {
		home := isolateAgentHookHomes(t)

		missing, err := runAgentSetup(t, "--check", "pi", "opencode")
		require.Error(t, err)
		require.Len(t, missing.Rows, 2)
		require.Equal(t, "pi", missing.Rows[0].Agent)
		require.Equal(t, "missing", missing.Rows[0].State)
		require.Equal(t, "kata agent-hook install pi", missing.Rows[0].NextStep)
		require.Equal(t, 0, missing.Rows[0].HookCount)
		require.Equal(t, "opencode", missing.Rows[1].Agent)
		require.Equal(t, "missing", missing.Rows[1].State)
		require.Equal(t, "kata agent-hook install opencode", missing.Rows[1].NextStep)
		require.Equal(t, 0, missing.Rows[1].HookCount)

		// Setup without --check does not write Pi files, and OpenCode without
		// a runtime on PATH has no plugin API to install.
		t.Setenv("PATH", t.TempDir())
		_, err = runAgentSetup(t, "pi", "opencode")
		require.Error(t, err)
		piPath := filepath.Join(home, ".pi", "agent", "extensions", "kata.js")
		openCodeV2Path := filepath.Join(home, ".config", "opencode", "plugins", "kata-user", "index.js")
		require.NoFileExists(t, piPath)
		require.NoFileExists(t, openCodeV2Path)

		_, err = runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "install", "opencode", "--api", "v2", "--executable", os.Args[0])
		require.NoError(t, err)

		okReport, err := runAgentSetup(t, "--check", "pi", "opencode")
		require.NoError(t, err, okReport.Rows)
		require.Len(t, okReport.Rows, 2)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 3, okReport.Rows[0].HookCount)
		require.Equal(t, piPath, okReport.Rows[0].ConfigPath)
		require.Equal(t, "offline, cannot confirm runtime loading", okReport.Rows[0].Reason)
		require.Empty(t, okReport.Rows[0].NextStep)

		require.Equal(t, "ok", okReport.Rows[1].State)
		require.Equal(t, 2, okReport.Rows[1].HookCount)
		require.Equal(t, openCodeV2Path, okReport.Rows[1].ConfigPath)
		require.Equal(t, "offline, cannot confirm runtime loading", okReport.Rows[1].Reason)
		require.Empty(t, okReport.Rows[1].NextStep)

		textOut, stderr, err := clitest.ExecuteAgentHook(t, unreadableHookInput{}, "agent", "setup", "--check", "pi", "opencode")
		require.NoError(t, err, stderr)
		require.Empty(t, stderr)
		require.Contains(t, textOut, "3 hooks in ~/.pi/agent/extensions/kata.js (offline, cannot confirm runtime loading)")
		require.Contains(t, textOut, "2 hooks in ~/.config/opencode/plugins/kata-user/index.js (offline, cannot confirm runtime loading)")
		require.Contains(t, textOut, "Done.")
	})

	t.Run("opencode v1 plugin passes check", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		t.Setenv("PATH", t.TempDir())
		_, err := runHookSetup(t, "install", "opencode", "--api", "v1", "--executable", os.Args[0])
		require.NoError(t, err)

		report, err := runAgentSetup(t, "--check", "opencode")
		require.NoError(t, err, report.Rows)
		require.Len(t, report.Rows, 1)
		require.Equal(t, "ok", report.Rows[0].State)
		require.Equal(t, 2, report.Rows[0].HookCount)
		require.Equal(t, filepath.Join(home, ".config", "opencode", "plugin", "kata-user.js"), report.Rows[0].ConfigPath)
		require.Equal(t, "offline, cannot confirm runtime loading", report.Rows[0].Reason)
	})

	t.Run("pi partial states and attention-only preference", func(t *testing.T) {
		isolateAgentHookHomes(t)

		// Contract-only is outdated until attention is installed.
		_, err := runHookSetup(t, "install", "pi", "--contract-only", "--executable", os.Args[0])
		require.NoError(t, err)
		partial, err := runAgentSetup(t, "--check", "pi")
		require.Error(t, err)
		require.Equal(t, "outdated", partial.Rows[0].State)
		require.Equal(t, 1, partial.Rows[0].HookCount)
		require.Equal(t, "attention hooks are not installed", partial.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install pi", partial.Rows[0].NextStep)

		// Full install then removing contract-only names missing contract.
		_, err = runHookSetup(t, "install", "pi", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "uninstall", "pi", "--contract-only")
		require.NoError(t, err)
		noContract, err := runAgentSetup(t, "--check", "pi")
		require.Error(t, err)
		require.Equal(t, "outdated", noContract.Rows[0].State)
		require.Equal(t, 2, noContract.Rows[0].HookCount)
		require.Equal(t, "contract hook is not installed", noContract.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install pi --contract-only", noContract.Rows[0].NextStep)

		// Following the suggested next step restores ok.
		_, err = runHookSetup(t, "install", "pi", "--contract-only", "--executable", os.Args[0])
		require.NoError(t, err)
		okReport, err := runAgentSetup(t, "--check", "pi")
		require.NoError(t, err, okReport.Rows)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 3, okReport.Rows[0].HookCount)

		// Attention-only with --contract=false records preference and passes check.
		_, err = runHookSetup(t, "install", "pi", "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		attnOnly, err := runAgentSetup(t, "--check", "pi")
		require.NoError(t, err, attnOnly.Rows)
		require.Equal(t, "ok", attnOnly.Rows[0].State)
		require.Equal(t, 2, attnOnly.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere; offline, cannot confirm runtime loading", attnOnly.Rows[0].Reason)
	})

	t.Run("opencode partial states and unregistered v2 plugin", func(t *testing.T) {
		home := isolateAgentHookHomes(t)

		// Contract-only is missing attention start.
		_, err := runHookSetup(t, "install", "opencode", "--api", "v2", "--contract-only", "--executable", os.Args[0])
		require.NoError(t, err)
		partial, err := runAgentSetup(t, "--check", "opencode")
		require.Error(t, err)
		require.Equal(t, "outdated", partial.Rows[0].State)
		require.Equal(t, 1, partial.Rows[0].HookCount)
		require.Equal(t, "attention start hook is not installed", partial.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install opencode", partial.Rows[0].NextStep)

		// Full install then removing contract-only names missing contract.
		_, err = runHookSetup(t, "install", "opencode", "--api", "v2", "--executable", os.Args[0])
		require.NoError(t, err)
		_, err = runHookSetup(t, "uninstall", "opencode", "--contract-only")
		require.NoError(t, err)
		noContract, err := runAgentSetup(t, "--check", "opencode")
		require.Error(t, err)
		require.Equal(t, "outdated", noContract.Rows[0].State)
		require.Equal(t, 1, noContract.Rows[0].HookCount)
		require.Equal(t, "contract hook is not installed", noContract.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install opencode --contract-only", noContract.Rows[0].NextStep)

		// Restoring contract and then removing registration from opencode.json reports outdated.
		_, err = runHookSetup(t, "install", "opencode", "--api", "v2", "--contract-only", "--executable", os.Args[0])
		require.NoError(t, err)
		openCodeCfg := filepath.Join(home, ".config", "opencode", "opencode.json")
		writeAgentHookConfig(t, openCodeCfg, map[string]any{"plugin": []any{}})
		unregistered, err := runAgentSetup(t, "--check", "opencode")
		require.Error(t, err)
		require.Equal(t, "outdated", unregistered.Rows[0].State)
		require.Equal(t, 0, unregistered.Rows[0].HookCount)
		require.Equal(t, "kata agent-hook install opencode", unregistered.Rows[0].NextStep)

		// Attention-only with --contract=false passes check.
		_, err = runHookSetup(t, "install", "opencode", "--api", "v2", "--contract=false", "--executable", os.Args[0])
		require.NoError(t, err)
		attnOnly, err := runAgentSetup(t, "--check", "opencode")
		require.NoError(t, err, attnOnly.Rows)
		require.Equal(t, "ok", attnOnly.Rows[0].State)
		require.Equal(t, 1, attnOnly.Rows[0].HookCount)
		require.Equal(t, "contract supplied elsewhere; offline, cannot confirm runtime loading", attnOnly.Rows[0].Reason)
	})

	t.Run("corrupted pi extension reports unknown with status command", func(t *testing.T) {
		home := isolateAgentHookHomes(t)
		piPath := filepath.Join(home, ".pi", "agent", "extensions", "kata.js")
		require.NoError(t, os.MkdirAll(filepath.Dir(piPath), 0o700))
		require.NoError(t, os.WriteFile(piPath, []byte("// user-authored extension\n"), 0o600))

		report, err := runAgentSetup(t, "--check", "pi")
		require.Error(t, err)
		require.Equal(t, "unknown", report.Rows[0].State)
		require.Contains(t, report.Rows[0].Reason, "preserving Pi extension")
		require.Equal(t, "kata agent-hook status pi", report.Rows[0].NextStep)
	})
}

func TestAgentSetupCheckOtherOfflineHarnesses(t *testing.T) {
	t.Run("gemini ok and outdated when executable is deleted", func(t *testing.T) {
		isolateAgentHookHomes(t)
		stale := filepath.Join(t.TempDir(), executableName("kata"))
		require.NoError(t, os.WriteFile(stale, []byte("fixture"), 0o700)) //nolint:gosec // Executable fixture in a temporary directory.

		_, err := runHookSetup(t, "install", "gemini", "--executable", stale)
		require.NoError(t, err)
		okReport, err := runAgentSetup(t, "--check", "gemini")
		require.NoError(t, err, okReport.Rows)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 3, okReport.Rows[0].HookCount)
		require.Equal(t, "offline, cannot confirm runtime loading", okReport.Rows[0].Reason)

		require.NoError(t, os.Remove(stale))
		outdated, err := runAgentSetup(t, "--check", "gemini")
		require.Error(t, err)
		require.Equal(t, "outdated", outdated.Rows[0].State)
		require.Equal(t, "Kata hooks need updating", outdated.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install gemini", outdated.Rows[0].NextStep)
	})

	t.Run("muse suggests managed-attention and passes after enabling it", func(t *testing.T) {
		isolateAgentHookHomes(t)

		_, err := runHookSetup(t, "install", "muse", "--executable", os.Args[0])
		require.NoError(t, err)
		partial, err := runAgentSetup(t, "--check", "muse")
		require.Error(t, err)
		require.Equal(t, "outdated", partial.Rows[0].State)
		require.Equal(t, 1, partial.Rows[0].HookCount)
		require.Equal(t, "attention hooks are not installed", partial.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install muse --managed-attention", partial.Rows[0].NextStep)

		_, err = runHookSetup(t, "install", "muse", "--managed-attention", "--executable", os.Args[0])
		require.NoError(t, err)
		okReport, err := runAgentSetup(t, "--check", "muse")
		require.NoError(t, err, okReport.Rows)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 3, okReport.Rows[0].HookCount)
	})

	t.Run("attention-only harness kimi reports missing and ok cleanly", func(t *testing.T) {
		isolateAgentHookHomes(t)

		missing, err := runAgentSetup(t, "--check", "kimi")
		require.Error(t, err)
		require.Equal(t, "Kimi", missing.Rows[0].AgentName)
		require.Equal(t, "missing", missing.Rows[0].State)
		require.Equal(t, "attention hooks are not installed", missing.Rows[0].Reason)
		require.Equal(t, "kata agent-hook install kimi", missing.Rows[0].NextStep)

		_, err = runHookSetup(t, "install", "kimi", "--executable", os.Args[0])
		require.NoError(t, err)
		okReport, err := runAgentSetup(t, "--check", "kimi")
		require.NoError(t, err, okReport.Rows)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 2, okReport.Rows[0].HookCount)
		require.Equal(t, "offline, cannot confirm runtime loading", okReport.Rows[0].Reason)
	})

	t.Run("agy alias inspects antigravity hooks", func(t *testing.T) {
		isolateAgentHookHomes(t)

		_, err := runHookSetup(t, "install", "antigravity", "--executable", os.Args[0])
		require.NoError(t, err)
		okReport, err := runAgentSetup(t, "--check", "agy")
		require.NoError(t, err, okReport.Rows)
		require.Equal(t, "Antigravity CLI", okReport.Rows[0].AgentName)
		require.Equal(t, "ok", okReport.Rows[0].State)
		require.Equal(t, 2, okReport.Rows[0].HookCount)
	})
}

func installClaudeAgentFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, executableName("claude")), []byte("fixture"), 0700)) //nolint:gosec // Executable fixture in a temporary directory.
	t.Setenv("PATH", dir)
}

// installCodexAgentFixture puts a fake Codex app-server first on PATH.
func installCodexAgentFixture(t *testing.T, mode string) {
	t.Helper()
	dir := filepath.Dir(realdaemon.Program(t, "codex"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KATA_TEST_CODEX_AGENT", mode)
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func TestAgentSetupForeignOfflineAppearsInDoctor(t *testing.T) {
	isolateAgentHookHomes(t)
	path, err := agenthook.ConfigPath(agenthook.AgentGemini)
	require.NoError(t, err)
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native gemini start", "_managedBy": "fixture-manager:x"}}}}}})
	capability, err := lookupAgentHookCapability("gemini")
	require.NoError(t, err)
	status, owned, err := inspectOfflineAgentSetupWithPrefs(t.Context(), capability, t.TempDir(), config.AgentHooksConfig{})
	require.NoError(t, err)
	require.True(t, owned)
	require.Equal(t, "foreign", string(status.State))
	require.Contains(t, status.Reason, "fixture-manager")
	require.Contains(t, status.NextStep, "--replace")
	checks := doctorInstalledOtherAgents(t.Context(), t.TempDir())
	found := false
	for _, check := range checks {
		if check.ID == "agent.gemini" {
			found = true
			require.Contains(t, check.Summary, "fixture-manager")
			require.Contains(t, check.Fix, "--replace")
		}
	}
	require.True(t, found)
}

func TestAgentSetupForeignDuplicateDoesNotBlockRepair(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			installClaudeAgentFixture(t)
			_, err := runAgentSetup(t, "claude")
			require.NoError(t, err)
			path := filepath.Join(home, "claude", "settings.json")
			doc := readAgentHookConfig(t, path)
			groups := doc["hooks"].(map[string]any)["SessionStart"].([]any)
			for _, raw := range groups {
				group := raw.(map[string]any)
				kept := []any{}
				for _, rawHandler := range group["hooks"].([]any) {
					handler := rawHandler.(map[string]any)
					kind := classifyAgentHookHandler(agenthook.AgentClaude, handler)
					if kind == contractHook && !stale {
						continue
					}
					if kind == attentionStartHook && stale {
						handler["command"] = filepath.Join(t.TempDir(), "kata") + " agent-hook attention-native claude start"
					}
					kept = append(kept, handler)
					if kind == attentionStartHook {
						duplicate := maps.Clone(handler)
						duplicate["_managedBy"] = "fixture-manager:x"
						kept = append(kept, duplicate)
					}
				}
				group["hooks"] = kept
			}
			writeAgentHookConfig(t, path, doc)
			if stale {
				report, err := runAgentSetup(t, "--check", "claude")
				require.Error(t, err, report.Rows)
				require.Equal(t, string(agentsetup.StateForeign), report.Rows[0].State)
				require.Contains(t, report.Rows[0].NextStep, "--replace")
				return
			}
			report, err := runAgentSetup(t, "claude")
			require.NoError(t, err, report.Rows)
			entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
			require.NoError(t, err)
			contract, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
			require.True(t, contract && start && end)
			found := false
			for _, entry := range entries {
				if entry.ForeignKind == attentionStartHook && entry.ManagedBy == "fixture-manager" {
					found = true
				}
			}
			require.True(t, found)
			report, err = runAgentSetup(t, "claude", "--check")
			require.NoError(t, err, report.Rows)
		})
	}
}

func TestAgentSetupForeignAdviceKeepsContractPreference(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installClaudeAgentFixture(t)
	path := filepath.Join(home, "claude", "settings.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native claude start", "_managedBy": "fixture-manager:x"}}}}}})
	opts := nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: os.Args[0], Attention: true}
	status, err := checkAgentSetupWithOptions(t.Context(), "claude", t.TempDir(), opts, agentSetupRequiredKinds(opts))
	require.NoError(t, err)
	require.Equal(t, agentsetup.StateForeign, status.State)
	require.Contains(t, status.NextStep, "--contract=false --replace")
}

func TestAgentSetupForeignDuplicateOfflineIgnoresMissingExecutable(t *testing.T) {
	isolateAgentHookHomes(t)
	_, err := runHookSetup(t, "install", "gemini", "--executable", os.Args[0])
	require.NoError(t, err)
	path, err := agenthook.ConfigPath(agenthook.AgentGemini)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	groups = append(groups, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": filepath.Join(t.TempDir(), "kata") + " agent-hook attention-native gemini start", "_managedBy": "fixture-manager:x"}}})
	hooks["SessionStart"] = groups
	writeAgentHookConfig(t, path, doc)
	report, err := runAgentSetup(t, "--check", "gemini")
	require.NoError(t, err, report.Rows)
	require.Equal(t, "ok", report.Rows[0].State)
}

func TestOfflineSetupReportsForeignHookWhenExecutableMoved(t *testing.T) {
	isolateAgentHookHomes(t)
	executable := filepath.Join(t.TempDir(), executableName("kata"))
	require.NoError(t, os.Symlink(os.Args[0], executable))
	_, err := runHookSetup(t, "install", "gemini", "--executable", executable)
	require.NoError(t, err)
	require.NoError(t, os.Remove(executable))
	path, err := agenthook.ConfigPath(agenthook.AgentGemini)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	hooks["SessionStart"] = append(groups, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native gemini start", "_managedBy": "other:hook"}}})
	writeAgentHookConfig(t, path, doc)
	capability, err := lookupAgentHookCapability("gemini")
	require.NoError(t, err)
	status, _, err := inspectOfflineAgentSetupWithPrefs(t.Context(), capability, t.TempDir(), config.AgentHooksConfig{})
	require.NoError(t, err)
	require.Equal(t, agentsetup.StateForeign, status.State)
	require.Contains(t, status.NextStep, "--replace")
}

func TestOfflineSetupReportsForeignEndWhenStartMissing(t *testing.T) {
	isolateAgentHookHomes(t)
	_, err := runHookSetup(t, "install", "gemini")
	require.NoError(t, err)
	path, err := agenthook.ConfigPath(agenthook.AgentGemini)
	require.NoError(t, err)
	doc := readAgentHookConfig(t, path)
	hooks := doc["hooks"].(map[string]any)
	hooks["SessionStart"] = slices.DeleteFunc(hooks["SessionStart"].([]any), func(group any) bool {
		return strings.Contains(fmt.Sprint(group), "attention")
	})
	hooks["SessionEnd"] = append(hooks["SessionEnd"].([]any), map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native gemini end", "_managedBy": "other:hook"}}})
	writeAgentHookConfig(t, path, doc)
	capability, err := lookupAgentHookCapability("gemini")
	require.NoError(t, err)
	status, _, err := inspectOfflineAgentSetupWithPrefs(t.Context(), capability, t.TempDir(), config.AgentHooksConfig{})
	require.NoError(t, err)
	require.Equal(t, agentsetup.StateForeign, status.State, status.Reason)
	require.Contains(t, status.NextStep, "--replace")
}

func TestAgentSetupRepairsBlockedGroupWithMetadata(t *testing.T) {
	installCodexAgentFixture(t, "normal")
	t.Setenv("TEST_HOOK_TRUST", "trusted")
	for agent, file := range map[string]string{"codex": "hooks.json", "claude": "settings.json"} {
		t.Run(agent, func(t *testing.T) {
			path := filepath.Join(isolateAgentHookHomes(t), agent, file)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			data := `{"hooks":{"SessionStart":[{"async":true,"description":"custom","hooks":[{"type":"command","command":"kata agent-hook contract ` + agent + `"}]}]}}`
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			opts := nativeAgentHookOptions{Agent: agent, ConfigPath: path, Executable: os.Args[0], Contract: true}
			plan, err := planKitAgentHooks(opts, false)
			require.NoError(t, err)
			_, err = publishNativeAgentHookPlan(plan)
			require.NoError(t, err)
			status, err := checkAgentSetupWithOptions(t.Context(), agent, t.TempDir(), opts, []agentHookKind{contractHook})
			require.NoError(t, err)
			require.Equal(t, "ok", string(status.State), status.Reason)
		})
	}
}
