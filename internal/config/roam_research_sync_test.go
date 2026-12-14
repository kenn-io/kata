package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestRoamResearchSyncConfig(t *testing.T) {
	read := func(body string) (*config.DaemonConfig, error) {
		home := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[roam_research_sync]\n"+body), 0600))
		return config.ReadDaemonConfigForHome(home)
	}
	got, err := read("")
	require.NoError(t, err)
	require.Equal(t, "KATA_ROAM_RESEARCH_TOKEN", got.RoamResearchSync.TokenEnv)
	got, err = read("graph='notes'\ntransport='mcp'\nendpoint='http://127.0.0.1:4000/mcp'\ntoken_env='EXAMPLE_TOKEN'")
	require.NoError(t, err)
	require.Equal(t, "notes", got.RoamResearchSync.Graph)
	require.Equal(t, "http://127.0.0.1:4000/mcp", got.RoamResearchSync.Endpoint)
	require.Equal(t, "EXAMPLE_TOKEN", got.RoamResearchSync.TokenEnv)
	for _, body := range []string{"transport='mcp'", "graph='../graph'", "token='secret'", "token_env='invalid-name'", "endpoint='http://remote.example:4000'", "endpoint='http://localhost:9999'", "endpoint='http://user@127.0.0.1:4000'", "endpoint='http://127.0.0.1:4000/?token=value'", "endpoint='http://127.0.0.1:4000/other'"} {
		_, err := read(body)
		require.Error(t, err, body)
	}
}

func TestRoamResearchRejectsEmptyPort(t *testing.T) {
	for _, cfg := range []config.RoamResearchSyncConfig{{Endpoint: "http://127.0.0.1:/"}, {Transport: "mcp", Endpoint: "http://[::1]:/mcp"}} {
		_, err := config.NormalizeRoamResearchSyncConfig(cfg)
		require.Error(t, err)
	}
}
