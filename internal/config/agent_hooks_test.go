package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestReadAgentHooksConfig(t *testing.T) {
	cases := []struct {
		name, text   string
		wantClaude   bool
		wantCodex    bool
		wantErr      string
		missing      bool
		directory    bool
		daemonAccept bool
	}{
		{name: "missing file", missing: true, wantClaude: true, wantCodex: true},
		{name: "config is directory", directory: true, wantErr: "read"},
		{name: "empty section", text: "[agent_hooks]", wantClaude: true, wantCodex: true, daemonAccept: true},
		{name: "empty agent section", text: "[agent_hooks.claude]", wantClaude: true, wantCodex: true, daemonAccept: true},
		{name: "unrelated invalid settings ignored", text: "[auth]\ntoken_file = '/missing/credential'\n[web]\npublic_origin = 'invalid'\n[agent_hooks.claude]\ncontract = false", wantClaude: false, wantCodex: true},
		{name: "claude contract false", text: "[agent_hooks.claude]\ncontract = false", wantClaude: false, wantCodex: true, daemonAccept: true},
		{name: "claude contract true", text: "[agent_hooks.claude]\ncontract = true", wantClaude: true, wantCodex: true, daemonAccept: true},
		{name: "both claude and codex false", text: "[agent_hooks.claude]\ncontract = false\n[agent_hooks.codex]\ncontract = false", wantClaude: false, wantCodex: false, daemonAccept: true},
		{name: "dotted key", text: "[agent_hooks]\nclaude.contract = false", wantClaude: false, wantCodex: true, daemonAccept: true},
		{name: "inline table", text: "[agent_hooks]\nclaude = { contract = false }", wantClaude: false, wantCodex: true, daemonAccept: true},
		{name: "quoted unrelated key", text: "\"agent_hooks.claude\" = false", wantClaude: true, wantCodex: true},
		{name: "unknown agent", text: "[agent_hooks.claud]\ncontract = false", wantErr: "unknown agent"},
		{name: "non-canonical alias rejected", text: "[agent_hooks.agy]\ncontract = false", wantErr: "unknown agent"},
		{name: "unknown field", text: "[agent_hooks.claude]\ncontracts = false", wantErr: "agent_hooks.claude.contracts"},
		{name: "wrong type", text: "[agent_hooks.claude]\ncontract = 'false'", wantErr: "agent_hooks.claude.contract"},
		{name: "top level non-table", text: "[agent_hooks]\ncontract = false", wantErr: "agent_hooks"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			path := filepath.Join(home, "config.toml")
			if tc.directory {
				require.NoError(t, os.Mkdir(path, 0o700))
			} else if !tc.missing {
				require.NoError(t, os.WriteFile(path, []byte(tc.text), 0o600))
			}
			got, err := config.ReadAgentHooksConfig()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Contains(t, err.Error(), filepath.Join(home, "config.toml"))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantClaude, got.ContractEnabled("claude"))
			assert.Equal(t, tc.wantCodex, got.ContractEnabled("codex"))
			if tc.daemonAccept {
				_, err := config.ReadDaemonConfig()
				require.NoError(t, err, "daemon config should accept client [agent_hooks] section")
			}
		})
	}
}
