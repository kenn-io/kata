package daemoncmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/telemetry"
)

// The daemon mount uses its own MCP bearer and calls its authenticated REST API.
func TestDaemonServesMCPWithSeparateBearer(t *testing.T) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	httpClient := &http.Client{Transport: transport}
	for _, tt := range []struct {
		name, listen, web, host, contentType string
		startup                              string
		unavailable, checkMountPolicy        bool
		identity                             bool
	}{
		{name: "shared TCP", listen: "127.0.0.1:0", web: "public_origin = 'https://daemon.example'\n", host: "daemon.example", contentType: "application/json", checkMountPolicy: true},
		{name: "identity TCP", listen: "127.0.0.1:0", web: "public_origin = 'https://daemon.example'\n", host: "daemon.example", contentType: "application/json", checkMountPolicy: true, identity: true},
		{name: "identity Unix with web listener", web: "listen = '127.0.0.1:0'\n", contentType: "application/json", checkMountPolicy: true, identity: true},
		{name: "mixed-case JSON", listen: "127.0.0.1:0", web: "public_origin = 'https://daemon.example'\n", host: "daemon.example", contentType: "Application/JSON"},
		{name: "Unix with web listener", web: "listen = '127.0.0.1:0'\n", contentType: "application/json"},
		{name: "startup sections", listen: "127.0.0.1:0", contentType: "application/json", startup: `startup_sections = [" issue_mutation "]`},
		{name: "unknown startup section", listen: "127.0.0.1:0", startup: `startup_sections = ["missing"]`, unavailable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.listen == "" && runtime.GOOS == "windows" {
				t.Skip("Unix sockets are not supported on Windows")
			}
			clitest.ResetFlags(t)
			home := clitest.DeploymentHome(t)
			t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
			t.Setenv("KATA_AUTH_TOKEN", "example-daemon-token")
			t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
			t.Setenv("KATA_MCP_STARTUP_SECTIONS", "")
			capture := &clitest.CLIUseTelemetry{}
			orig := newTelemetryReporter
			newTelemetryReporter = func(telemetry.Options) telemetry.Client { return capture }
			t.Cleanup(func() { newTelemetryReporter = orig })
			//nolint:gosec // G101: names a fixture environment variable, not a credential.
			tokenConfig := `token_env = "KATA_MCP_TEST_TOKEN"`
			identityConfig := ""
			if tt.identity {
				tokenConfig = ""
				identityConfig = "[auth]\ntoken = 'example-daemon-token'\nrequire_token_identity = true\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(identityConfig+`[mcp]
enabled = true
actor = " gateway-agent "
all_projects = true
`+tokenConfig+"\n"+tt.startup+`
[web]
`+tt.web), 0o600))
			store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
			_, err := store.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			if tt.identity {
				//nolint:gosec // G101: synthetic identity token used only by this test daemon.
				_, _, err = store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
					PlaintextToken: "test-mcp-token", Actor: "token-agent", AdminActor: db.BootstrapActor,
				})
				require.NoError(t, err)
			}
			require.NoError(t, store.Close())

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- runDaemonWithListen(ctx, tt.listen, false, false) }()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-done:
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Errorf("daemon did not stop cleanly: %v", err)
					}
				// HTTP shutdown gives unused new connections over five seconds to idle.
				// Match the full-daemon federation ingress test's cleanup budget.
				case <-time.After(15 * time.Second):
					t.Error("daemon did not stop after context cancellation")
				}
			})
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
			require.NoError(t, err)
			var record kitdaemon.RuntimeRecord
			var startupErr error
			var exited bool
			require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: daemon startup publishes readiness only through its runtime record file
				select {
				case err := <-done:
					done <- err
					startupErr, exited = err, true
					return true
				default:
				}
				body, readErr := os.ReadFile(runtimePath) //nolint:gosec // test-owned runtime path
				return readErr == nil && json.Unmarshal(body, &record) == nil
			}, 5*time.Second, 20*time.Millisecond)
			require.False(t, exited, "daemon exited during startup: %v", startupErr)
			wantMCP := "serving"
			if tt.unavailable {
				wantMCP = "unavailable"
			}
			require.Equal(t, wantMCP, record.Metadata["mcp"])
			endpoint := "http://" + record.Address + "/mcp"
			if tt.listen == "" {
				require.Equal(t, kitdaemon.NetworkUnix, record.Network)
				endpoint = record.Metadata["web_origin"] + "/mcp"
			}
			callCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			if tt.unavailable {
				request, err := http.NewRequestWithContext(callCtx, http.MethodGet, "http://"+record.Address+"/api/v1/ping", nil)
				require.NoError(t, err)
				response, err := httpClient.Do(request)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, http.StatusOK, response.StatusCode)

				request, err = http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, nil)
				require.NoError(t, err)
				response, err = httpClient.Do(request)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
			} else {
				if tt.checkMountPolicy {
					request, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, nil)
					require.NoError(t, err)
					request.Host = tt.host
					request.Header.Set("Authorization", "Bearer example-daemon-token")
					response, err := httpClient.Do(request)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					require.Equal(t, http.StatusUnauthorized, response.StatusCode)
				}
				if tt.checkMountPolicy {
					raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "server/discover", "params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": clitest.CurrentMCPProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}})
					require.NoError(t, err)
					request, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
					require.NoError(t, err)
					request.Host = tt.host
					request.Header.Set("Authorization", "Bearer test-mcp-token")
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("Accept", "application/json, text/event-stream")
					request.Header.Set("Mcp-Protocol-Version", clitest.CurrentMCPProtocolVersion)
					request.Header.Set("Mcp-Method", "server/discover")
					response, err := httpClient.Do(request)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					require.Equal(t, http.StatusOK, response.StatusCode)
				}
				mcpTransport := clitest.NewAuthenticatedMCPHTTPTestTransport(endpoint)
				mcpTransport.HTTPClient.Transport = clitest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
					clone := request.Clone(request.Context())
					clone.Host = tt.host
					clone.Header.Set("Authorization", "Bearer test-mcp-token")
					if clone.Method == http.MethodPost {
						clone.Header.Set("Content-Type", tt.contentType)
					}
					return transport.RoundTrip(clone)
				})
				session, err := clitest.NewMCPHTTPTestClient().Connect(callCtx, mcpTransport, &sdkmcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
				require.NoError(t, err)
				defer func() { _ = session.Close() }()
				clitest.AssertMCPHTTPPublicIcon(t, httpClient, endpoint, tt.host, session.InitializeResult().ServerInfo)
				if tt.checkMountPolicy {
					loaded, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{Name: "kata_load_tokens"})
					require.NoError(t, err)
					require.False(t, loaded.IsError)
					section := loaded.StructuredContent.(map[string]any)
					require.Equal(t, false, section["available"])
					require.Equal(t, false, section["loaded"])
				}
				tools, err := session.ListTools(callCtx, nil)
				require.NoError(t, err)
				if tt.startup != "" {
					require.True(t, slices.ContainsFunc(tools.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "kata_create" }))
				}
				if tt.checkMountPolicy {
					loaded, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{Name: "kata_load_issue_mutation"})
					require.NoError(t, err)
					require.False(t, loaded.IsError)
					created, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{Name: "kata_create", Arguments: map[string]any{
						"project": "example-project", "title": "Gateway issue", "idempotency_key": "gateway-issue",
					}})
					require.NoError(t, err)
					require.False(t, created.IsError, "%v", created.Content)
					issue := created.StructuredContent.(map[string]any)["issue"].(map[string]any)
					wantActor := "gateway-agent"
					if tt.identity {
						wantActor = "token-agent"
					}
					require.Equal(t, wantActor, issue["author"])
					//nolint:kennlint // sleeptest: Tool-use reporting finishes asynchronously through the daemon REST API.
					require.Eventually(t, func() bool {
						capture.Mu.Lock()
						defer capture.Mu.Unlock()
						return slices.Contains(capture.Events, "agent_active")
					}, 5*time.Second, time.Millisecond)
				}
			}
		})
	}
}

func TestDaemonMCPPreflightRejectsInvalidAuthority(t *testing.T) {
	for _, tt := range []struct{ name, listen, config, want string }{
		{"proxy actor", "127.0.0.1:7777", "[auth.proxy]\ntrusted_actor_header = 'X-Kata-Actor'\ntrusted_proxy_listeners = ['127.0.0.1:7777']\n[mcp]\nenabled = true\nactor = 'gateway-agent'\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", `[mcp] enabled cannot be combined with [auth.proxy] trusted_actor_header: the daemon MCP endpoint's REST calls carry no proxy actor header; run "kata mcp serve --http" with REST access through a listener outside trusted_proxy_listeners or through the proxy that sets the actor header`},
		{"proxy actor on expanded IPv6", "[0:0:0:0:0:0:0:1]:7777", "[auth.proxy]\ntrusted_actor_header = 'X-Kata-Actor'\ntrusted_proxy_listeners = ['[::1]:7777']\n[mcp]\nenabled = true\nactor = 'gateway-agent'\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", `[mcp] enabled cannot be combined with [auth.proxy] trusted_actor_header: the daemon MCP endpoint's REST calls carry no proxy actor header; run "kata mcp serve --http" with REST access through a listener outside trusted_proxy_listeners or through the proxy that sets the actor header`},
		{"proxy actor on another listener", "127.0.0.1:7777", "[auth.proxy]\ntrusted_actor_header = 'X-Kata-Actor'\ntrusted_proxy_listeners = ['127.0.0.1:8888']\n[mcp]\nenabled = true\nactor = 'gateway-agent'\nall_projects = true\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", ""},
		{"no project scope", "127.0.0.1:7777", "[mcp]\nenabled = true\nactor = 'gateway-agent'\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", "[mcp] enabled requires projects or all_projects = true"},
		{"empty project list", "127.0.0.1:7777", "[mcp]\nenabled = true\nactor = 'gateway-agent'\nprojects = []\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", "[mcp] enabled requires projects or all_projects = true"},
		{"projects and all projects", "127.0.0.1:7777", "[mcp]\nenabled = true\nactor = 'gateway-agent'\nprojects = ['alpha']\nall_projects = true\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", "[mcp] projects and all_projects cannot both be set"},
		{"no token source", "127.0.0.1:7777", "[mcp]\nenabled = true\n", "[mcp] enabled requires token_file or token_env"},
		{"blank configured actor", "127.0.0.1:7777", "[mcp]\nenabled = true\nactor = '  '\ntoken_env = 'KATA_MCP_TEST_TOKEN'\n", "kata actor is required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.DeploymentHome(t)
			t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600))
			_, err := preflightDaemonStartup(t.Context(), tt.listen, false, false)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}
