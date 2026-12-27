package mcpcmd

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestDaemonMCPShutdownJoinsActivity(t *testing.T) {
	for _, mode := range []string{"static token", "modern identity", "legacy identity"} {
		t.Run(mode, func(t *testing.T) {
			home := clitest.DeploymentHome(t)
			store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			_, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "test-mcp-token", Actor: "example-agent", AdminActor: db.BootstrapActor}) //nolint:gosec // G101: fixture token used only by the in-memory test server.
			require.NoError(t, err)
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				previousNow := cli.CLIUseNow
				// Pause a reporter before it reaches its file operations, after the
				// tool response can return. Shutdown must still wait for this worker.
				cli.CLIUseNow = func() time.Time {
					close(started)
					<-release
					return time.Now()
				}
				t.Cleanup(func() { cli.CLIUseNow = previousNow })
				auth := config.AuthConfig{Token: "bootstrap-token", RequireTokenIdentity: mode != "static token"}
				backend := daemon.NewServer(httpd.Config{DB: store, Auth: auth})
				t.Cleanup(func() { require.NoError(t, backend.Close()) })
				rest := clitest.NewMemoryServer(t, backend.Handler())
				address, err := url.Parse(rest.URL)
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				handler, stopMCP, err := NewDaemonMCPHandler(ctx, store, config.MCPConfig{Actor: "example-agent", AllProjects: true, StartupSections: []string{"projects"}}, "test-mcp-token", kitdaemon.Endpoint{Network: "tcp", Address: address.Host}, auth)
				require.NoError(t, err)
				t.Cleanup(stopMCP)
				t.Cleanup(unblock)
				gateway := clitest.NewMemoryServer(t, handler)
				if mode == "legacy identity" {
					transport := clitest.NewAuthenticatedMCPHTTPTestTransport(gateway.URL + "/mcp")
					session, err := clitest.NewMCPHTTPTestClient().Connect(ctx, transport, &sdkmcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
					require.NoError(t, err)
					_, err = session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_projects", Arguments: map[string]any{}})
					require.NoError(t, err)
					require.NoError(t, session.Close())
				} else {
					status, response := mcpRPCWithBearer(t, gateway.URL+"/mcp", "test-mcp-token", "tools/call", map[string]any{"name": "kata_projects", "arguments": map[string]any{}})
					require.Equal(t, http.StatusOK, status)
					require.NotContains(t, response, "error")
				}
				<-started
				gateway.Close()
				stopped := make(chan struct{})
				go func() {
					stopMCP()
					close(stopped)
				}()
				synctest.Wait()
				select {
				case <-stopped:
					assert.Fail(t, "shutdown returned while a telemetry worker still owned the data directory")
				default:
				}
				unblock()
				<-stopped
			})
		})
	}
}
