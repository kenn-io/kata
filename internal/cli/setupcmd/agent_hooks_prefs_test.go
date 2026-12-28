package setupcmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
)

func TestRewriteAgentHooksConfigTOML(t *testing.T) {
	t.Run("create from empty", func(t *testing.T) {
		got, err := rewriteAgentHooksConfigTOML(nil, map[string]bool{"claude": false})
		require.NoError(t, err)
		require.Equal(t, "[agent_hooks.claude]\ncontract = false\n", string(got))
	})

	t.Run("preserve comments and unrelated sections", func(t *testing.T) {
		in := "# leading comment\n[tui]\nmouse = true # keep me\n"
		got, err := rewriteAgentHooksConfigTOML([]byte(in), map[string]bool{"claude": false})
		require.NoError(t, err)
		require.Contains(t, string(got), "# leading comment\n[tui]\nmouse = true # keep me\n")
		require.Contains(t, string(got), "[agent_hooks.claude]\ncontract = false\n")

		cleared, err := rewriteAgentHooksConfigTOML(got, map[string]bool{"claude": true})
		require.NoError(t, err)
		require.Equal(t, in, string(cleared))
	})

	t.Run("preserve sibling agent when clearing one", func(t *testing.T) {
		in := "[agent_hooks.claude]\ncontract = false\n\n[agent_hooks.codex]\ncontract = false\n"
		got, err := rewriteAgentHooksConfigTOML([]byte(in), map[string]bool{"claude": true})
		require.NoError(t, err)
		prefs, err := config.ParseAgentHooksConfig(got)
		require.NoError(t, err)
		require.True(t, prefs.ContractEnabled("claude"))
		require.False(t, prefs.ContractEnabled("codex"))
		require.NotContains(t, string(got), "[agent_hooks.claude]")
	})

	t.Run("handles dotted and inline forms", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			in   string
		}{
			{"dotted", "[agent_hooks]\nclaude.contract = false\ncodex.contract = false\n"},
			{"inline agent", "[agent_hooks]\nclaude = { contract = false }\ncodex = { contract = false }\n"},
			{"inline root", "agent_hooks = { claude = { contract = false }, codex = { contract = false } }\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := rewriteAgentHooksConfigTOML([]byte(tc.in), map[string]bool{"claude": true})
				require.NoError(t, err)
				prefs, err := config.ParseAgentHooksConfig(got)
				require.NoError(t, err)
				require.True(t, prefs.ContractEnabled("claude"))
				require.False(t, prefs.ContractEnabled("codex"))
			})
		}
	})

	t.Run("updates existing contract = true in place", func(t *testing.T) {
		in := "[agent_hooks.claude]\n# note\ncontract = true\n"
		got, err := rewriteAgentHooksConfigTOML([]byte(in), map[string]bool{"claude": false})
		require.NoError(t, err)
		prefs, err := config.ParseAgentHooksConfig(got)
		require.NoError(t, err)
		require.False(t, prefs.ContractEnabled("claude"))
		require.Contains(t, string(got), "# note")
	})

	t.Run("preserves UTF-8 BOM", func(t *testing.T) {
		in := append([]byte{0xef, 0xbb, 0xbf}, []byte("[tui]\nmouse = true\n")...)
		got, err := rewriteAgentHooksConfigTOML(in, map[string]bool{"claude": false})
		require.NoError(t, err)
		require.True(t, len(got) > 3 && got[0] == 0xef && got[1] == 0xbb && got[2] == 0xbf)
	})
}
