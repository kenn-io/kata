package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestAgentOutputSectionIsReadByClientsAndAcceptedByDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[agent_output]\nline_width = 100\nindex_threshold = 0\n"), 0o600))

	got, err := config.ReadAgentOutputConfig()
	require.NoError(t, err)
	assert.Equal(t, config.AgentOutputConfig{LineWidth: new(100), IndexThreshold: new(0)}, got)

	_, err = config.ReadDaemonConfig()
	require.NoError(t, err, "a client-only section must not stop the daemon from starting")
}
