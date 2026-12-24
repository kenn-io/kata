package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
)

func TestKitAgentHookAttentionBundle(t *testing.T) {
	for _, target := range []string{"claude", "codex", "gemini", "copilot", "cursor", "qwen", "hermes"} {
		t.Run(target, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			opts := nativeAgentHookOptions{Agent: target, Scope: "user", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}
			plan, err := planKitAgentHooks(opts, false)
			require.NoError(t, err)
			require.True(t, plan.Contract)
			require.True(t, plan.AttentionStart)
			require.True(t, plan.AttentionEnd)
			_, err = publishNativeAgentHookPlan(plan)
			require.NoError(t, err)
			entries, err := inspectAgentHookEntries(agenthook.Agent(target), path)
			require.NoError(t, err)
			kinds := map[agentHookKind]int{}
			for _, entry := range entries {
				if entry.Kind != "" {
					kinds[entry.Kind]++
				}
				if target == "hermes" && entry.Kind == attentionEndHook {
					require.Equal(t, "on_session_finalize", entry.Event)
				}
			}
			startCount := 1
			if target == "hermes" {
				startCount = 2
			}
			require.Equal(t, map[agentHookKind]int{contractHook: 1, attentionStartHook: startCount, attentionEndHook: 1}, kinds)
			// Repair/reinstall is byte stable and default contract operations leave the
			// independently installed lifecycle directions present.
			before, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
			require.NoError(t, err)
			opts.Attention = false
			again, err := planKitAgentHooks(opts, false)
			require.NoError(t, err)
			changed, err := publishNativeAgentHookPlan(again)
			require.NoError(t, err)
			require.False(t, changed)
			after, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
			require.NoError(t, err)
			require.Equal(t, before, after)
			removal, err := planKitAgentHooks(opts, true)
			require.NoError(t, err)
			_, err = publishNativeAgentHookPlan(removal)
			require.NoError(t, err)
			entries, err = inspectAgentHookEntries(agenthook.Agent(target), path)
			require.NoError(t, err)
			require.Len(t, entries, startCount+1)
			opts.Attention = true
			removal, err = planKitAgentHooks(opts, true)
			require.NoError(t, err)
			_, err = publishNativeAgentHookPlan(removal)
			require.NoError(t, err)
			entries, err = inspectAgentHookEntries(agenthook.Agent(target), path)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestKitAgentHookAttentionTimeouts(t *testing.T) {
	for _, tc := range []struct {
		agent string
		end   time.Duration
	}{{"codex", 3 * time.Second}, {"claude", 10 * time.Second}} {
		t.Run(tc.agent, func(t *testing.T) {
			opts := nativeAgentHookOptions{Agent: tc.agent}
			require.Equal(t, 10*time.Second, kitAgentHookRegistration(opts, attentionStartHook).Hooks[0].Timeout)
			require.Equal(t, tc.end, kitAgentHookRegistration(opts, attentionEndHook).Hooks[0].Timeout)
		})
	}
}

func TestKitAgentHookCodexEndTimeoutUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := nativeAgentHookOptions{Agent: "codex", Scope: "user", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}
	plan, err := planKitAgentHooks(opts, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	before, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	legacy := bytes.Replace(before, []byte(`"timeout": 3`), []byte(`"timeout": 10`), 1)
	require.NoError(t, os.WriteFile(path, legacy, 0o600)) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	plan, err = planKitAgentHooks(opts, false)
	require.NoError(t, err)
	changed, err := publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	require.True(t, changed)
	after, err := os.ReadFile(path) //nolint:gosec // G304: isolated native configuration fixture under TempDir.
	require.NoError(t, err)
	require.Equal(t, before, after)
	plan, err = planKitAgentHooks(opts, false)
	require.NoError(t, err)
	changed, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestKitAgentHookClaudeAttentionUsesLifecycleMatchers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	plan, err := planKitAgentHooks(nativeAgentHookOptions{
		Agent: "claude", ConfigPath: path, Executable: "kata", Contract: true, Attention: true,
	}, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)

	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	var start, end, contract []agentHookEntry
	for _, entry := range entries {
		switch entry.Kind {
		case attentionStartHook:
			start = append(start, entry)
		case attentionEndHook:
			end = append(end, entry)
		case contractHook:
			contract = append(contract, entry)
		}
	}
	require.Len(t, start, 1)
	require.Equal(t, "SessionStart", start[0].Event)
	require.Equal(t, "startup|resume|clear", start[0].Matcher)
	require.Len(t, end, 1)
	require.Equal(t, "SessionEnd", end[0].Event)
	require.Equal(t, "logout|prompt_input_exit|bypass_permissions_disabled|other", end[0].Matcher)
	require.Len(t, contract, 1)
	require.Empty(t, contract[0].Matcher, "attention lifecycle filters must not narrow contract delivery")
}

func TestKitAgentHookClaudeTerminalMatcherCountsAsCoverage(t *testing.T) {
	entry := agentHookEntry{
		Kind:    attentionEndHook,
		Event:   "SessionEnd",
		Matcher: "logout|prompt_input_exit|bypass_permissions_disabled|other",
	}
	require.True(t, kitAgentHookMatcherCoversLifecycle(agenthook.AgentClaude, entry))

	entry.Matcher = "logout"
	require.False(t, kitAgentHookMatcherCoversLifecycle(agenthook.AgentClaude, entry), "a subset of terminal reasons is not complete coverage")
}

func TestKitAgentHookBundlePreservesForeignHandlers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	foreign := []byte(`{"theme":"authored","hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo authored-before"},{"command":"kata agent-hook attention-native claude start && echo custom"}]}],"SessionEnd":[{"hooks":[{"command":"echo authored-end"}]}]}}`)
	require.NoError(t, os.WriteFile(path, foreign, 0600))
	plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	entries, err := inspectAgentHookEntries(agenthook.AgentClaude, path)
	require.NoError(t, err)
	var commands []string
	for _, entry := range entries {
		if entry.Kind == "" {
			commands = append(commands, entry.Command)
		}
	}
	require.Equal(t, []string{"echo authored-end", "echo authored-before", "kata agent-hook attention-native claude start && echo custom"}, commands)
}

func TestKitAgentHookHermesReplacementStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "hermes", ConfigPath: path, Executable: "kata", Attention: true}, false)
	require.NoError(t, err)
	_, err = publishNativeAgentHookPlan(plan)
	require.NoError(t, err)
	entries, err := inspectAgentHookEntries(agenthook.AgentHermes, path)
	require.NoError(t, err)
	var events []string
	for _, entry := range entries {
		if entry.Kind == attentionStartHook {
			events = append(events, entry.Event)
		}
	}
	require.ElementsMatch(t, []string{"on_session_start", "on_session_reset"}, events)
}

func TestKitAgentHookConfiguredRejectsConditionalHandlers(t *testing.T) {
	for _, tc := range []struct {
		name, foreign string
	}{
		{"owned only", ""},
		{"mixed", `{"command":"foreign hook"},`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			data := `{"hooks":{"SessionStart":[{"hooks":[{"command":"kata agent-hook contract claude","async":true}]},{"enabled":false,"hooks":[` + tc.foreign + `{"command":"kata agent-hook attention-native claude start"}]}]}}`
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path}, true)
			require.NoError(t, err)
			require.False(t, plan.CurrentContract)
			require.False(t, plan.CurrentAttentionStart)
			plan, err = planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}, false)
			require.NoError(t, err)
			var document map[string]any
			require.NoError(t, json.Unmarshal(plan.Changes[0].Content, &document))
			groups := document["hooks"].(map[string]any)["SessionStart"].([]any)
			var disabled []any
			for _, raw := range groups {
				group := raw.(map[string]any)
				if group["enabled"] == false {
					disabled = append(disabled, group)
				}
			}
			if tc.foreign == "" {
				require.Empty(t, disabled)
			} else {
				require.Equal(t, []any{map[string]any{"enabled": false, "hooks": []any{map[string]any{"command": "foreign hook"}}}}, disabled)
			}
			entries, err := parseAgentHookEntries(agenthook.AgentClaude, plan.Changes[0].Content)
			require.NoError(t, err)
			count := 0
			for _, entry := range entries {
				if entry.Kind == attentionStartHook {
					count++
					require.NotContains(t, entry.GroupFields, "enabled")
				}
			}
			require.Equal(t, 1, count)
		})
	}

	t.Run("codex keeps foreign group index", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hooks.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[{"if":"condition","hooks":[{"type":"command","command":"/old/kata agent-hook contract codex"},{"type":"command","command":"foreign-hook"}]}]}}`), 0600))
		out, err := runHookSetup(t, "install", "codex", "--config", path, "--executable", os.Args[0])
		require.NoError(t, err)
		require.Contains(t, out, "Codex will ask to re-trust shifted hooks; open Codex and run /hooks.")
		data, err := os.ReadFile(path) //nolint:gosec // Path is a config fixture under TempDir.
		require.NoError(t, err)
		var document map[string]any
		require.NoError(t, json.Unmarshal(data, &document))
		groups := document["hooks"].(map[string]any)["SessionStart"].([]any)
		conditional := groups[0].(map[string]any)
		require.Equal(t, "condition", conditional["if"])
		require.Equal(t, "foreign-hook", conditional["hooks"].([]any)[0].(map[string]any)["command"])
	})
}

func TestCodexForkMatcherCoverage(t *testing.T) {
	for _, test := range []struct {
		kind    agentHookKind
		legacy  string
		current string
	}{
		{attentionStartHook, "startup|resume|clear", codexSessionStartMatcher},
		{contractHook, "startup|resume|clear|compact", codexContractSessionStartMatcher},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			entry := agentHookEntry{Kind: test.kind, Matcher: test.legacy}
			require.False(t, kitAgentHookMatcherCoversLifecycle(agenthook.AgentCodex, entry))
			entry.Matcher = test.current
			require.True(t, kitAgentHookMatcherCoversLifecycle(agenthook.AgentCodex, entry))
			require.Regexp(t, entry.Matcher, "fork")
			if test.kind == attentionStartHook {
				require.NotRegexp(t, entry.Matcher, "compact")
			}
		})
	}
}

func TestKitAgentHookConfiguredRejectsRestrictiveMatchers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[{"matcher":"^never$","hooks":[{"command":"kata agent-hook contract claude"},{"command":"kata agent-hook attention-native claude start"}]}]}}`), 0600))
	plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path}, true)
	require.NoError(t, err)
	require.False(t, plan.CurrentContract)
	require.False(t, plan.CurrentAttentionStart)
	plan, err = planKitAgentHooks(nativeAgentHookOptions{Agent: "claude", ConfigPath: path, Executable: "kata", Contract: true, Attention: true}, false)
	require.NoError(t, err)
	require.True(t, plan.Contract)
	require.True(t, plan.AttentionStart)
}

func TestKitAgentHookAttentionMatchesExactSource(t *testing.T) {
	for _, target := range []string{"gemini", "qwen"} {
		t.Run(target, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			plan, err := planKitAgentHooks(nativeAgentHookOptions{Agent: target, ConfigPath: path, Executable: "kata", Attention: true}, false)
			require.NoError(t, err)
			entries, err := parseAgentHookEntries(agenthook.Agent(target), plan.Changes[0].Content)
			require.NoError(t, err)
			var sources []string
			for _, source := range []string{"startup", "resume", "clear"} {
				for _, entry := range entries {
					if entry.Kind == attentionStartHook && (entry.Matcher == "" || entry.Matcher == source) {
						sources = append(sources, source)
					}
				}
			}
			require.Equal(t, []string{"startup", "resume", "clear"}, sources)
		})
	}
}
