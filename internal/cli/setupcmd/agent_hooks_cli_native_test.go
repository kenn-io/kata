package setupcmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

func TestAgentHooksManagedAttentionHelpDisclosesGlobalScope(t *testing.T) {
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "--help")
	require.NoError(t, err)
	require.Contains(t, out, "all Muse managed hooks")
	require.Contains(t, out, "KATA_AUTH_TOKEN")
}

func TestAgentHooksCLIProjectBundle(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "codex", "--scope", "project", "--attention", "--workspace", dir, "--executable", os.Args[0])
	require.NoError(t, err)
	path := filepath.Join(dir, ".codex", "hooks.json")
	entries, err := inspectAgentHookEntries(agenthook.AgentCodex, path)
	require.NoError(t, err)
	contract, start, end := kitAgentHookConfigured(agenthook.AgentCodex, entries)
	require.True(t, contract)
	require.True(t, start)
	require.True(t, end)
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "codex", "--scope", "project", "--workspace", dir, "--executable", os.Args[0])
	require.NoError(t, err)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "codex", "--scope", "project", "--workspace", dir, "--contract-only")
	require.NoError(t, err)
	entries, err = inspectAgentHookEntries(agenthook.AgentCodex, path)
	require.NoError(t, err)
	contract, start, end = kitAgentHookConfigured(agenthook.AgentCodex, entries)
	require.False(t, contract)
	require.True(t, start)
	require.True(t, end)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "codex", "--scope", "project", "--attention", "--workspace", dir)
	require.NoError(t, err)
	entries, err = inspectAgentHookEntries(agenthook.AgentCodex, path)
	require.NoError(t, err)
	contract, start, end = kitAgentHookConfigured(agenthook.AgentCodex, entries)
	require.False(t, contract)
	require.False(t, start)
	require.False(t, end)
}

func TestAgentHooksCLIPrevalidateAllTargets(t *testing.T) {
	home := isolateAgentHookHomes(t)
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "hermes", "--scope", "project", "--workspace", home, "--executable", os.Args[0])
	require.ErrorContains(t, err, "no verified project")
	_, err = os.Stat(filepath.Join(home, ".claude", "settings.json"))
	require.True(t, os.IsNotExist(err))
}

func TestAgentHooksCLISourceDataAndAttentionOnlyArtifact(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi-runtime"))
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "pi", "--attention", "--source", "prompt with spaces.md", "--executable", os.Args[0])
	require.NoError(t, err)
	path := filepath.Join(home, "pi-runtime", "extensions", "kata.js")
	data, err := os.ReadFile(path) //nolint:gosec // G304: generated configuration fixture stays inside the isolated test home.
	require.NoError(t, err)
	meta, err := parsePiAgentHookMetadata(data)
	require.NoError(t, err)
	wantSource, err := filepath.Abs("prompt with spaces.md")
	require.NoError(t, err)
	require.Equal(t, wantSource, meta.Source)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "pi", "--contract-only")
	require.NoError(t, err)
	data, err = os.ReadFile(path) //nolint:gosec // G304: generated configuration fixture stays inside the isolated test home.
	require.NoError(t, err)
	meta, err = parsePiAgentHookMetadata(data)
	require.NoError(t, err)
	require.False(t, meta.Contract)
	require.True(t, meta.Attention)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "--source", "custom.md", "--executable", os.Args[0])
	require.ErrorContains(t, err, "--source")
}

func TestAgentHooksCLIUserSourceIsAnchoredToInstallWorkingDirectory(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installDir := t.TempDir()
	source := filepath.Join("prompts", "contract.md")
	require.NoError(t, os.Mkdir(filepath.Join(installDir, "prompts"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(installDir, source), []byte("custom contract"), 0600))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi-runtime"))
	t.Chdir(installDir)
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "pi", "--attention", "--source", source, "--executable", os.Args[0])
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(home, "pi-runtime", "extensions", "kata.js")) //nolint:gosec // G304: generated configuration fixture stays inside the isolated test home.
	require.NoError(t, err)
	meta, err := parsePiAgentHookMetadata(data)
	require.NoError(t, err)
	want, err := filepath.Abs(source)
	require.NoError(t, err)
	require.Equal(t, want, meta.Source)
}

func TestAgentHooksCLIProjectSourceStaysWorkspaceRelative(t *testing.T) {
	isolateAgentHookHomes(t)
	workspace := t.TempDir()
	t.Chdir(t.TempDir())
	source := filepath.Join("prompts", "contract.md")
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "pi", "--scope", "project", "--workspace", workspace, "--attention", "--source", source, "--executable", os.Args[0])
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(workspace, ".pi", "extensions", "kata.js")) //nolint:gosec // G304: generated configuration fixture stays in TempDir.
	require.NoError(t, err)
	meta, err := parsePiAgentHookMetadata(data)
	require.NoError(t, err)
	require.Equal(t, source, meta.Source)
}

func TestAgentHooksCLIStatusConfiguredCapabilities(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi-runtime"))
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "pi", "--attention", "--executable", os.Args[0])
	require.NoError(t, err)
	path := filepath.Join(home, "pi-runtime", "extensions", "kata.js")
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", "pi", "--json")
	require.NoError(t, err)
	var report struct {
		Harnesses []struct {
			Scope      string `json:"scope"`
			Configured struct {
				Contract       bool `json:"contract"`
				AttentionStart bool `json:"attention_start"`
				AttentionEnd   bool `json:"attention_end"`
			} `json:"configured"`
			Capabilities agentHookCapability `json:"capabilities"`
		} `json:"harnesses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Harnesses, 1)
	require.Equal(t, "user", report.Harnesses[0].Scope)
	require.True(t, report.Harnesses[0].Configured.Contract)
	require.True(t, report.Harnesses[0].Configured.AttentionStart)
	require.True(t, report.Harnesses[0].Configured.AttentionEnd)
	require.Equal(t, "pi", report.Harnesses[0].Capabilities.Name)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentHooksCLIExtraNativeContract(t *testing.T) {
	clitest.ResetFlags(t)
	payload := fmt.Sprintf(`{"session_id":"one","hook_event_name":"SessionStart","cwd":%q}`, writeKataWorkspace(t, t.TempDir()))
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(payload), "agent-hook", "contract", "droid")
	require.NoError(t, err)
	var result struct {
		Hook struct {
			Event string `json:"hookEventName"`
			Text  string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, "SessionStart", result.Hook.Event)
	require.NotEmpty(t, result.Hook.Text)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "contract", "pi")
	require.ErrorContains(t, err, "native extension")
}

func TestAgentHooksCLIAllCapabilityGaps(t *testing.T) {
	home := isolateAgentHookHomes(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".grok"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config", "muse"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "claude"), 0700))
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "--all", "--contract-only", "--executable", os.Args[0], "--json")
	require.NoError(t, err)
	var report struct {
		Results []agentHookMutation `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	for _, result := range report.Results {
		if result.Harness == "grok" {
			require.Equal(t, "skipped", result.State)
			require.Contains(t, result.Reason, "attention only")
		}
	}
	clitest.ResetFlags(t)
	out, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "--all", "--attention", "--executable", os.Args[0], "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	for _, result := range report.Results {
		if result.Harness == "muse" {
			require.Equal(t, "partial", result.State)
			require.Contains(t, result.Reason, "--managed-attention")
		}
	}
}

func TestAgentHooksCLIPluginProviders(t *testing.T) {
	for _, target := range []string{"amp", "opencode"} {
		t.Run(target, func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			args := []string{"agent-hook", "install", target, "--attention", "--executable", os.Args[0], "--json"}
			if target == "opencode" {
				t.Setenv("PATH", t.TempDir())
				args = append(args, "--api", "v2")
			}
			clitest.ResetFlags(t)
			_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
			require.NoError(t, err)
			clitest.ResetFlags(t)
			out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", target, "--json")
			require.NoError(t, err)
			var report struct {
				Harnesses []struct {
					Configured struct {
						Contract bool `json:"contract"`
						Start    bool `json:"attention_start"`
						End      bool `json:"attention_end"`
					} `json:"configured"`
				} `json:"harnesses"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &report))
			require.Len(t, report.Harnesses, 1)
			require.True(t, report.Harnesses[0].Configured.Contract)
			require.True(t, report.Harnesses[0].Configured.Start)
			require.False(t, report.Harnesses[0].Configured.End)
			clitest.ResetFlags(t)
			_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", target, "--attention", "--json")
			require.NoError(t, err)
			plan, err := planPluginAgentHooks(nativeAgentHookOptions{Agent: target, Scope: "user", Home: home}, target, true)
			require.NoError(t, err)
			require.False(t, plan.CurrentContract)
			require.False(t, plan.CurrentAttentionStart)
		})
	}
}

func TestAgentHooksCLIStatusRestrictiveMatcher(t *testing.T) {
	isolateAgentHookHomes(t)
	workspace := t.TempDir()
	user := filepath.Join(t.TempDir(), "settings.json")
	content := []byte(`{"hooks":{"SessionStart":[{"matcher":"^never$","hooks":[{"command":"kata agent-hook contract claude"}]}]}}`)
	require.NoError(t, os.WriteFile(user, content, 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".claude"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".claude", "settings.json"), content, 0600))
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", "claude", "--config", user, "--workspace", workspace, "--json")
	require.NoError(t, err)
	var report struct {
		Harnesses []struct {
			User struct {
				Present bool `json:"present"`
			} `json:"user"`
			Configured struct {
				Contract bool `json:"contract"`
			} `json:"configured"`
			Duplicate bool `json:"duplicate"`
		} `json:"harnesses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Harnesses, 1)
	require.False(t, report.Harnesses[0].User.Present)
	require.False(t, report.Harnesses[0].Configured.Contract)
	require.False(t, report.Harnesses[0].Duplicate)
}

func TestAgentHooksCLIStatusUnmanageableNativeConfig(t *testing.T) {
	for _, target := range []string{"muse", "openclaw"} {
		t.Run(target, func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			path := filepath.Join(home, ".config", "muse", "settings.json")
			content := []byte(`{"theme":"authored"}`)
			if target == "openclaw" {
				path = filepath.Join(home, ".openclaw", "openclaw.json")
				content = []byte(`{"$include":"authored.json"}`)
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
			require.NoError(t, os.WriteFile(path, content, 0600))
			for _, names := range [][]string{nil, {target}} {
				clitest.ResetFlags(t)
				out, diagnostic, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), append(append([]string{"agent-hook", "status", "--scope", "user"}, names...), "--json")...)
				require.Error(t, err)
				require.Empty(t, out)
				require.ErrorContains(t, err, strconv.Quote(path))
				var failure struct {
					Error struct {
						Data json.RawMessage `json:"data"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(diagnostic), &failure))
				var report struct {
					Harnesses []struct {
						Harness         string              `json:"harness"`
						InspectionError string              `json:"inspection_error"`
						Capabilities    agentHookCapability `json:"capabilities"`
					} `json:"harnesses"`
				}
				require.NoError(t, json.Unmarshal(failure.Error.Data, &report))
				if len(names) == 0 {
					require.Len(t, report.Harnesses, len(agentHookCapabilities()))
				} else {
					require.Len(t, report.Harnesses, 1)
				}
				found := false
				for _, row := range report.Harnesses {
					if row.Harness == target {
						found = true
						require.NotEmpty(t, row.InspectionError)
						require.Equal(t, target, row.Capabilities.Name)
					}
				}
				require.True(t, found)
			}
			after, err := os.ReadFile(path) //nolint:gosec // G304: isolated authored configuration fixture under TempDir.
			require.NoError(t, err)
			require.Equal(t, content, after)
		})
	}
}

func TestAgentHooksCLIStatusRejectsUnsupportedConfigFlag(t *testing.T) {
	isolateAgentHookHomes(t)
	for _, args := range [][]string{{"pi"}, {"amp"}, {"opencode", "--scope", "project"}} {
		clitest.ResetFlags(t)
		_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), append(append([]string{"agent-hook", "status"}, args...), "--config", filepath.Join(t.TempDir(), "settings.json"), "--json")...)
		require.Error(t, err)
	}
}

func TestAgentHookDryRunDoesNotPublish(t *testing.T) {
	home := isolateAgentHookHomes(t)
	workspace := t.TempDir()
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "codex", "--local", "--workspace", workspace, "--attention", "--dry", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"dry_run":true`)
	require.Contains(t, out, `"action":"create"`)
	_, err = os.Stat(filepath.Join(workspace, ".codex"))
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(home, ".codex", "hooks.json"))
	require.True(t, os.IsNotExist(err))
}

func TestAgentHookDryRunMatchesApply(t *testing.T) {
	for _, target := range []string{"codex", "pi"} {
		t.Run(target, func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi-runtime"))
			workspace := t.TempDir()
			for _, verb := range []string{"install", "uninstall"} {
				args := []string{"agent-hook", verb, target, "--attention", "--workspace", workspace, "--json"}
				if verb == "install" {
					args = append(args, "--executable", os.Args[0])
				}
				clitest.ResetFlags(t)
				preview, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), append(args, "--dry-run")...)
				require.NoError(t, err)
				var dry struct {
					DryRun  bool                `json:"dry_run"`
					Results []agentHookMutation `json:"results"`
				}
				require.NoError(t, json.Unmarshal([]byte(preview), &dry))
				require.True(t, dry.DryRun)
				require.Len(t, dry.Results, 1)
				require.True(t, dry.Results[0].Changed)
				require.NotEmpty(t, dry.Results[0].Changes)
				clitest.ResetFlags(t)
				applied, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
				require.NoError(t, err)
				var applyResult struct {
					Results []agentHookMutation `json:"results"`
				}
				require.NoError(t, json.Unmarshal([]byte(applied), &applyResult))
				require.Equal(t, dry.Results[0].Changed, applyResult.Results[0].Changed)
				require.Equal(t, dry.Results[0].State, applyResult.Results[0].State)
				require.Nil(t, applyResult.Results[0].Changes)
				predicted := dry.Results[0].After
				clitest.ResetFlags(t)
				again, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), append(args, "--dry")...)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal([]byte(again), &dry))
				require.False(t, dry.Results[0].Changed)
				require.Equal(t, predicted, dry.Results[0].Before)
			}
		})
	}
}

func TestAgentHookDryRunValidatesAndDoesNotPrompt(t *testing.T) {
	isolateAgentHookHomes(t)
	workspace := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(workspace, ".codex")))
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "codex", "--local", "--workspace", workspace, "--dry")
	require.ErrorContains(t, err, "outside project root")
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestAgentHookDryRunMuseConsent(t *testing.T) {
	home := isolateAgentHookHomes(t)
	input := strings.NewReader("y\n")
	out, diagnostic, err := runMuseSetup(t, true, input, "muse", "--dry", "--executable", os.Args[0])
	require.NoError(t, err)
	require.Empty(t, diagnostic)
	require.Equal(t, 2, input.Len())
	require.Contains(t, out, "partial")
	require.Contains(t, out, "--managed-attention")
	_, err = os.Stat(filepath.Join(home, ".config", "muse"))
	require.True(t, os.IsNotExist(err))
	out, diagnostic, err = runMuseSetup(t, true, unreadableHookInput{}, "muse", "--managed-attention", "--dry", "--executable", os.Args[0])
	require.NoError(t, err)
	require.Empty(t, diagnostic)
	require.Contains(t, out, "managed_hooks_env_vars")
	require.Contains(t, out, "KATA_AUTH_TOKEN")
	require.Contains(t, out, "create "+filepath.Join(home, ".config", "muse", "settings.json"))
	require.Contains(t, out, "create "+filepath.Join(home, ".config", "muse", "kata-managed-hooks.json"))
	_, err = os.Stat(filepath.Join(home, ".config", "muse"))
	require.True(t, os.IsNotExist(err))
}

func TestAgentHookDryRunDuplicateDestinations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "config")
	plan := nativeAgentHookPlan{Changes: []nativeAgentHookChange{{Path: path}, {Path: path}}}
	_, _, err := prepareNativeAgentHookPlan(plan)
	require.ErrorContains(t, err, "duplicate native hook artifact")
	require.NoDirExists(t, filepath.Dir(path))
}

func TestAgentHookDryRunOpenCodeProbe(t *testing.T) {
	home := isolateAgentHookHomes(t)
	_, marker := installOpenCodeVersionFixture(t, "printf '2.0.0\\n'")
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "opencode", "--dry", "--executable", os.Args[0], "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"api":"v2"`)
	before, err := os.ReadFile(marker) //nolint:gosec // G304: synthetic probe marker.
	require.NoError(t, err)
	require.Contains(t, string(before), "probe")
	require.NoDirExists(t, filepath.Join(home, ".config", "opencode"))
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "opencode", "--dry", "--api", "v1", "--executable", os.Args[0])
	require.Error(t, err)
	before, err = os.ReadFile(marker) //nolint:gosec // G304: synthetic probe marker.
	require.NoError(t, err)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "opencode", "--dry")
	require.NoError(t, err)
	after, err := os.ReadFile(marker) //nolint:gosec // G304: synthetic probe marker.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAgentHookDryRunOutputModes(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	for _, mode := range []string{"human", "agent"} {
		clitest.ResetFlags(t)
		args := []string{"agent-hook", "install", "codex", "--local", "--workspace", dir, "--dry"}
		if mode == "agent" {
			args = append(args, "--agent")
		}
		out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
		require.NoError(t, err)
		if mode == "agent" {
			require.Contains(t, out, "dry_run=true")
			require.Contains(t, out, "change=create path=")
		} else {
			require.Contains(t, out, "would install")
		}
	}
}

func TestAgentHookDryRunJSONReportsEmptyChanges(t *testing.T) {
	home := isolateAgentHookHomes(t)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi-runtime"))
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "pi", "--dry", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"changes":[]`)
}

func TestAgentHookDryRunHumanListsFileActions(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "codex", "--local", "--workspace", dir, "--dry")
	require.NoError(t, err)
	require.Contains(t, out, "create "+filepath.Join(dir, ".codex", "hooks.json"))
}

func TestAgentHookDryRunMuseWarningOnlyForPolicyChange(t *testing.T) {
	isolateAgentHookHomes(t)
	_, _, err := runMuseSetup(t, false, unreadableHookInput{}, "muse", "--managed-attention", "--executable", os.Args[0])
	require.NoError(t, err)
	out, _, err := runMuseSetup(t, false, unreadableHookInput{}, "muse", "--managed-attention", "--dry", "--executable", os.Args[0])
	require.NoError(t, err)
	require.NotContains(t, out, "Would configure the user-wide")
}

func TestAgentHookDryRunMusePartialIsProspective(t *testing.T) {
	isolateAgentHookHomes(t)
	out, _, err := runMuseSetup(t, true, unreadableHookInput{}, "muse", "--dry", "--executable", os.Args[0])
	require.NoError(t, err)
	require.Contains(t, out, "would configure contract")
	require.NotContains(t, out, "contract configured;")
}

func TestAgentHookDryRunTextProfile(t *testing.T) {
	isolateAgentHookHomes(t)
	dir := t.TempDir()
	for _, mode := range []string{"human", "agent"} {
		for _, attention := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/attention=%t", mode, attention), func(t *testing.T) {
				clitest.ResetFlags(t)
				args := []string{"agent-hook", "install", "codex", "--local", "--workspace", dir, "--dry"}
				if mode == "agent" {
					args = append(args, "--agent")
				}
				if !attention {
					args = append(args, "--contract-only")
				}
				out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
				require.NoError(t, err)
				for _, expected := range []string{"scope=project", "selected_contract=true", fmt.Sprintf("selected_attention=%t", attention), "before_contract=false", "before_attention_start=false", "before_attention_end=false", "after_contract=true", fmt.Sprintf("after_attention_start=%t", attention), fmt.Sprintf("after_attention_end=%t", attention)} {
					require.Contains(t, out, expected)
				}
			})
		}
	}
}

func TestAgentHookDryRunTextProfileOpenCodeAPI(t *testing.T) {
	isolateAgentHookHomes(t)
	installOpenCodeVersionFixture(t, "printf '2.0.0\\n'")
	for _, mode := range []string{"human", "agent"} {
		clitest.ResetFlags(t)
		args := []string{"agent-hook", "install", "opencode", "--dry", "--executable", os.Args[0]}
		if mode == "agent" {
			args = append(args, "--agent")
		}
		out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
		require.NoError(t, err)
		require.Contains(t, out, "api=v2")
	}
}

func TestAgentHookDryRunOpenCodePartialRemovalWithoutRegistration(t *testing.T) {
	home := isolateAgentHookHomes(t)
	installOpenCodeVersionFixture(t, "printf '2.0.0\\n'")
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "opencode", "--attention", "--executable", os.Args[0])
	require.NoError(t, err)
	cfg := filepath.Join(home, ".config", "opencode", "opencode.json")
	require.NoError(t, os.WriteFile(cfg, []byte("{}\n"), 0600))
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "opencode", "--contract-only", "--dry", "--json")
	require.NoError(t, err)
	var report struct {
		Results []agentHookMutation `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Results, 1)
	require.False(t, report.Results[0].Before.AttentionStart)
	require.False(t, report.Results[0].After.AttentionStart)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "opencode", "--contract-only")
	require.NoError(t, err)
	clitest.ResetFlags(t)
	out, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", "opencode", "--json")
	require.NoError(t, err)
	var status struct {
		Harnesses []struct {
			Configured agentHookConfigured `json:"configured"`
		} `json:"harnesses"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	require.Len(t, status.Harnesses, 1)
	require.False(t, status.Harnesses[0].Configured.AttentionStart)
}

func TestAgentHookForeignInstallPreservesConfig(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	original := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native claude start","_managedBy":"fixture-manager:attention"}]}]}}`)
	require.NoError(t, os.WriteFile(path, original, 0600))
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "--attention", "--executable", os.Args[0])
	require.NoError(t, err)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated test-home fixture.
	require.NoError(t, err)
	require.Equal(t, original, after)
	require.Contains(t, out, "fixture-manager")
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "--contract=false", "--executable", os.Args[0])
	require.NoError(t, err)
	after, err = os.ReadFile(path) //nolint:gosec // G304: isolated test-home fixture.
	require.NoError(t, err)
	require.Equal(t, original, after)
	require.NoFileExists(t, filepath.Join(home, ".kata", "config.toml"))
}

func TestAgentHookForeignMixedAndReplace(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", "settings.json")
	foreign := map[string]any{"type": "command", "command": "kata agent-hook attention-native claude start", "_managedBy": "fixture-manager:attention"}
	owned := map[string]any{"type": "command", "command": "kata agent-hook attention-native claude start"}
	contract := map[string]any{"type": "command", "command": "kata agent-hook contract claude"}
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign, owned, contract}}}}})
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated test-home fixture.
	require.NoError(t, err)
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", "claude", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"managed_by":"fixture-manager"`)
	clitest.ResetFlags(t)
	out, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "--executable", os.Args[0])
	require.NoError(t, err)
	require.Contains(t, out, "fixture-manager")
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated test-home fixture.
	require.NoError(t, err)
	require.Equal(t, before, after)
	clitest.ResetFlags(t)
	out, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "claude")
	require.NoError(t, err)
	require.Contains(t, out, "fixture-manager")
	require.Contains(t, out, "partial")
	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "fixture-manager", entries[0].ManagedBy)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "claude", "--replace", "--executable", os.Args[0])
	require.NoError(t, err)
	entries, err = inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	require.Empty(t, entries[0].ManagedBy)
	_, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
	require.True(t, start)
	require.True(t, end)
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "claude", "--replace")
	require.NoError(t, err)
	entries, err = inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestAgentHookForeignManagerVariants(t *testing.T) {
	for _, tc := range []struct {
		name            string
		agent           agenthook.Agent
		config, manager string
	}{
		{"handler", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native claude start","_managedBy":"fixture-manager:attention"}]}]}}`, "fixture-manager"},
		{"escaped-tag", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native claude start","_managed\u0042y":"fixture-manager:x"}]}]}}`, "fixture-manager"},
		{"group", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"_managedBy":"fixture-manager:attention","hooks":[{"type":"command","command":"kata agent-hook attention-native claude start"}]}]}}`, "fixture-manager"},
		{"bare", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native claude start","_managedBy":"fixture-manager"}]}]}}`, "fixture-manager"},
		{"comment", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native claude start # fixture-manager:x"}]}]}}`, "fixture-manager"},
		{"windows-comment", agenthook.AgentCodex, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"kata agent-hook attention-native codex start","commandWindows":"kata agent-hook attention-native codex start # fixture-manager:x"}]}]}}`, "fixture-manager"},
		{"copilot-comment", agenthook.AgentCopilot, `{"hooks":{"SessionStart":[{"type":"command","bash":"\"/tmp/kata#fixture/kata\" agent-hook attention-native copilot start # fixture-manager:x","powershell":"& '/tmp/kata#fixture/kata' agent-hook attention-native copilot start # fixture-manager:x"}]}}`, "fixture-manager"},
		{"legacy-comment", agenthook.AgentClaude, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"  kata attention-hook start # fixture-manager:x  "}]}]}}`, "fixture-manager"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := parseAgentHookEntries(tc.agent, []byte(tc.config))
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, tc.manager, entries[0].ManagedBy)
			require.Equal(t, attentionStartHook, entries[0].ForeignKind)
			require.Empty(t, entries[0].Kind)
		})
	}
}

func TestAgentHookForeignHermesLifecycle(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "hermes", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	original := []byte("hooks:\n  on_session_start:\n    - command: kata agent-hook attention-native hermes start\n      _managedBy: fixture-manager:attention\n")
	require.NoError(t, os.WriteFile(path, original, 0600))
	opts := nativeAgentHookOptions{Agent: "hermes", ConfigPath: path, Executable: os.Args[0], Contract: true, Attention: true}
	plan, err := planKitAgentHooks(opts, false)
	require.NoError(t, err)
	require.Len(t, plan.Foreign, 1)
	require.False(t, nativeAgentHookPlanChanged(plan))
	opts.Replace = true
	plan, err = planKitAgentHooks(opts, false)
	require.NoError(t, err)
	require.True(t, nativeAgentHookPlanChanged(plan))
	require.NotContains(t, string(plan.Changes[0].Content), "_managedBy")
}

func TestAgentHookForeignContractExcludedFromTakeover(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			home := isolateAgentHookHomes(t)
			path := filepath.Join(home, "claude", "settings.json")
			foreign := map[string]any{"type": "command", "command": "kata agent-hook contract claude", "_managedBy": "fixture-manager:contract"}
			writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{foreign}}}}})
			clitest.ResetFlags(t)
			args := []string{"agent-hook", "install", "claude", "--contract=false", "--executable", os.Args[0]}
			if replace {
				args = append(args, "--replace")
			}
			_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), args...)
			require.NoError(t, err)
			entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
			require.NoError(t, err)
			_, start, end := kitAgentHookConfigured(agenthook.AgentClaude, entries)
			require.True(t, start && end)
			found := false
			for _, entry := range entries {
				if entry.ForeignKind == contractHook && entry.ManagedBy == "fixture-manager" {
					found = true
				}
			}
			require.True(t, found)
			prefs, err := config.ReadAgentHooksConfig()
			require.NoError(t, err)
			require.False(t, prefs.ContractEnabled("claude"))
		})
	}
}

func TestAgentHookReplaceRetainsOwnedEntries(t *testing.T) {
	home := isolateAgentHookHomes(t)
	path := filepath.Join(home, "claude", "settings.json")
	writeAgentHookConfig(t, path, map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "kata agent-hook attention-native claude start"}}}}}})
	plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: os.Args[0], Attention: true, Replace: true}, false)
	require.NoError(t, err)
	require.True(t, plan.CurrentOwnedAttention)
}

func TestCopilotHookOwnershipAndHashPath(t *testing.T) {
	home := isolateAgentHookHomes(t)
	dir := filepath.Join(t.TempDir(), "c#tools")
	require.NoError(t, os.MkdirAll(dir, 0700))
	exe := filepath.Join(dir, executableName("kata"))
	require.NoError(t, os.WriteFile(exe, []byte("fixture"), 0700)) //nolint:gosec // executable fixture
	for range 2 {
		clitest.ResetFlags(t)
		_, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "copilot", "--executable", exe)
		require.NoError(t, err)
	}
	targets, err := selectNativeAgentHookTargets([]string{"copilot"}, false, "user", "", home)
	require.NoError(t, err)
	path := targets[0].path
	data, err := os.ReadFile(path) //nolint:gosec // G304: isolated test-home fixture.
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(data, &config))
	hooks := config["hooks"].(map[string]any)
	entry := hooks["SessionStart"].([]any)[0].(map[string]any)
	entry["_managedBy"] = "fixture-manager:contract"
	writeAgentHookConfig(t, path, config)
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "status", "copilot", "--json")
	require.NoError(t, err)
	require.Contains(t, out, "fixture-manager")
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "copilot", "--replace", "--executable", exe)
	require.NoError(t, err)
	entries, err := inspectAgentHookEntries(agenthook.AgentCopilot, path)
	require.NoError(t, err)
	for _, entry := range entries {
		require.Empty(t, entry.ManagedBy)
	}
	clitest.ResetFlags(t)
	_, _, err = clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "uninstall", "copilot")
	require.NoError(t, err)
}

func TestAgentHookReplaceWarnsForNonKitAgent(t *testing.T) {
	isolateAgentHookHomes(t)
	clitest.ResetFlags(t)
	out, _, err := clitest.ExecuteAgentHook(t, strings.NewReader(""), "agent-hook", "install", "droid", "--replace", "--executable", os.Args[0])
	require.NoError(t, err)
	require.Contains(t, out, "--replace has no effect")
}
