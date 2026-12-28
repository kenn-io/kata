package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agentOutputHome(t *testing.T, configTOML string) {
	t.Helper()
	for _, key := range []string{"OMPCODE", "KATA_AGENT_LINE_WIDTH", "KATA_AGENT_INDEX_THRESHOLD"} {
		t.Setenv(key, "")
	}
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	if configTOML != "" {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(configTOML), 0o600))
	}
}

func resolveAgentOutputForTest(t *testing.T) (AgentOutputSettings, []string) {
	t.Helper()
	var warnings []string
	settings := ResolveAgentOutput(func(message string) { warnings = append(warnings, message) })
	return settings, warnings
}

func TestResolveAgentOutputWidthSources(t *testing.T) {
	t.Run("omp shell wraps at 720 even though omp also sets CLAUDECODE", func(t *testing.T) {
		agentOutputHome(t, "")
		t.Setenv("OMPCODE", "1")
		t.Setenv("CLAUDECODE", "1")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 720, IndexThreshold: 16384}, got)
		assert.Empty(t, warnings)
	})
	t.Run("Claude Code alone and no harness do not wrap", func(t *testing.T) {
		agentOutputHome(t, "")
		t.Setenv("CLAUDECODE", "1")
		got, _ := resolveAgentOutputForTest(t)
		assert.Equal(t, 0, got.LineWidth)
		t.Setenv("CLAUDECODE", "")
		got, _ = resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 0, IndexThreshold: 16384}, got)
	})
	t.Run("config wins over detection and the environment wins over config", func(t *testing.T) {
		agentOutputHome(t, "[agent_output]\nline_width = 100\nindex_threshold = 8192\n")
		t.Setenv("OMPCODE", "1")
		got, _ := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 100, IndexThreshold: 8192}, got)

		t.Setenv("KATA_AGENT_LINE_WIDTH", "0")
		t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "0")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 0, IndexThreshold: 0}, got)
		assert.Empty(t, warnings)
	})
}

func TestResolveAgentOutputIgnoresInvalidValuesWithWarning(t *testing.T) {
	t.Run("invalid environment value falls back to config", func(t *testing.T) {
		agentOutputHome(t, "[agent_output]\nline_width = 100\n")
		t.Setenv("KATA_AGENT_LINE_WIDTH", "wide")
		t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "100")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 100, IndexThreshold: 16384}, got)
		assert.Equal(t, []string{
			`ignoring KATA_AGENT_LINE_WIDTH="wide": want 0 or a whole number of at least 80`,
			`ignoring KATA_AGENT_INDEX_THRESHOLD="100": want 0 or a whole number of at least 4096`,
		}, warnings)
	})
	t.Run("out-of-range config value falls back to detection", func(t *testing.T) {
		agentOutputHome(t, "[agent_output]\nline_width = 79\n")
		t.Setenv("OMPCODE", "1")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, 720, got.LineWidth)
		assert.Equal(t, []string{"ignoring [agent_output] line_width = 79: want 0 or a whole number of at least 80"}, warnings)
	})
	t.Run("malformed config file is skipped", func(t *testing.T) {
		agentOutputHome(t, "[agent_output\nline_width = 100\n")
		t.Setenv("OMPCODE", "1")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 720, IndexThreshold: 16384}, got)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "ignoring [agent_output]: parse ")
	})
	t.Run("unreadable section is skipped", func(t *testing.T) {
		agentOutputHome(t, "[agent_output]\nline_wdth = 100\n")
		got, warnings := resolveAgentOutputForTest(t)
		assert.Equal(t, AgentOutputSettings{LineWidth: 0, IndexThreshold: 16384}, got)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "ignoring [agent_output]: ")
		assert.Contains(t, warnings[0], "line_wdth")
	})
}
