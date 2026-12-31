package mcpcmd

import (
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/mcpdiscovery"
)

func TestMCPStatusJSONReportsPublishedListener(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	cleanup, err := mcpdiscovery.Publish(filepath.Join(home, "mcp"), "127.0.0.1:9876", "", "http://127.0.0.1:4321")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	for _, args := range [][]string{
		{"--json", "mcp", "status"},
		{"mcp", "status", "--json"},
		{"--format=json", "mcp", "status"},
		{"mcp", "status", "--format=json"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			output := clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...)
			var rows []mcpdiscovery.Endpoint
			require.NoError(t, json.Unmarshal(output, &rows))
			require.Len(t, rows, 1)
			assert.Equal(t, "http://127.0.0.1:9876/mcp", rows[0].URL)
			assert.Equal(t, "http://127.0.0.1:4321", rows[0].BackendURL)
		})
	}
}

func TestMCPStatusOmitsReusedLegacyPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	store := kitdaemon.RuntimeStore{Dir: filepath.Join(home, "mcp"), Prefix: "mcp"}
	record := kitdaemon.NewRuntimeRecord("kata-mcp", "", kitdaemon.Endpoint{Network: "tcp", Address: "127.0.0.1:9876"})
	record.ProcessIdentity, record.ProcessIdentityV2 = "", ""
	record.Metadata = map[string]string{"url": "http://127.0.0.1:9876/mcp"}
	_, err := store.Write(record)
	require.NoError(t, err)
	output := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "mcp", "status", "--json")
	require.Contains(t, string(output), record.Metadata["url"])

	record.StartedAt = time.Now().AddDate(-1, 0, 0)
	_, err = store.Write(record)
	require.NoError(t, err)
	output = clitest.ExecuteRoot(t, clitest.NewRootCmd(), "mcp", "status", "--json")
	assert.JSONEq(t, "[]", string(output))
}

func TestMCPStatusListsUncheckedListener(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	store := kitdaemon.RuntimeStore{Dir: filepath.Join(home, "mcp"), Prefix: "mcp"}
	record := kitdaemon.NewRuntimeRecord("kata-mcp", "", kitdaemon.Endpoint{Network: "tcp", Address: "127.0.0.1:9876"})
	record.ProcessIdentityV2 = "unknown-version"
	record.Metadata = map[string]string{"url": "http://127.0.0.1:9876/mcp"}
	_, err := store.Write(record)
	require.NoError(t, err)

	output := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "mcp", "status")
	assert.Contains(t, string(output), record.Metadata["url"])
	assert.Contains(t, string(output), "unchecked")
	output = clitest.ExecuteRoot(t, clitest.NewRootCmd(), "mcp", "status", "--json")
	var rows []struct {
		URL          string `json:"url"`
		PIDUnchecked bool   `json:"pid_unchecked"`
	}
	require.NoError(t, json.Unmarshal(output, &rows))
	require.Len(t, rows, 1)
	assert.Equal(t, record.Metadata["url"], rows[0].URL)
	assert.True(t, rows[0].PIDUnchecked)
}

func TestMCPStatusRejectsConflictingOutputModes(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "mcp", "status", "--json", "--format=human")
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, cli.ExitUsage, cliErr.ExitCode)
}
