package config

import (
	"fmt"
	"slices"
)

// AgentHookPreference holds user-scope hook selection overrides for one agent
// under [agent_hooks.<agent>] in <KATA_HOME>/config.toml.
type AgentHookPreference struct {
	Contract *bool `toml:"contract"`
}

// AgentHooksConfig holds client-only user-scope hook preferences under
// [agent_hooks] in <KATA_HOME>/config.toml, keyed by canonical agent name.
type AgentHooksConfig map[string]AgentHookPreference

// ContractEnabled reports whether Kata is expected to manage the contract hook
// for the named agent. An absent agent or omitted contract key defaults to true.
func (c AgentHooksConfig) ContractEnabled(agent string) bool {
	if pref, ok := c[agent]; ok && pref.Contract != nil {
		return *pref.Contract
	}
	return true
}

var knownAgentHookHarnesses = []string{
	"amp",
	"antigravity",
	"claude",
	"codex",
	"copilot",
	"cursor",
	"droid",
	"gemini",
	"grok",
	"hermes",
	"kimi",
	"kimi-code",
	"muse",
	"omp",
	"openclaw",
	"opencode",
	"pi",
	"qwen",
	"zcode",
}

// IsKnownAgentHookHarness reports whether name is a canonical agent hook target.
func IsKnownAgentHookHarness(name string) bool {
	return slices.Contains(knownAgentHookHarnesses, name)
}

// ReadAgentHooksConfig reads user-scope [agent_hooks] preferences from
// <KATA_HOME>/config.toml without resolving daemon credentials or validating
// unrelated settings.
func ReadAgentHooksConfig() (AgentHooksConfig, error) {
	var file struct {
		AgentHooks AgentHooksConfig `toml:"agent_hooks"`
	}
	path, err := decodeConfigSection("agent_hooks", &file)
	if err != nil {
		return nil, err
	}
	if err := validateAgentHooksConfig(file.AgentHooks); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return file.AgentHooks, nil
}

// ParseAgentHooksConfig parses and validates [agent_hooks] from raw config.toml bytes.
func ParseAgentHooksConfig(data []byte) (AgentHooksConfig, error) {
	var file struct {
		AgentHooks AgentHooksConfig `toml:"agent_hooks"`
	}
	if err := decodeSectionData(data, "agent_hooks", &file); err != nil {
		return nil, err
	}
	if err := validateAgentHooksConfig(file.AgentHooks); err != nil {
		return nil, err
	}
	return file.AgentHooks, nil
}

func validateAgentHooksConfig(cfg AgentHooksConfig) error {
	for agent := range cfg {
		if !IsKnownAgentHookHarness(agent) {
			return fmt.Errorf("agent_hooks.%s: unknown agent %q", agent, agent)
		}
	}
	return nil
}
