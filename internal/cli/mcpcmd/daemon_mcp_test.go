package mcpcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestDaemonMCPUnavailableHandler(t *testing.T) {
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	handler := DaemonMCPUnavailableHandler(errors.New(`project "missing" was not found`))
	buildLog := logs.String()
	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(buildLog), &entry))
	require.Equal(t, "ERROR", entry["level"])
	require.Equal(t, "daemon MCP endpoint disabled", entry["msg"])
	require.Equal(t, `project "missing" was not found`, entry["err"])
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), method, "/mcp", nil))
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
		require.Equal(t, "application/json", response.Header().Get("Content-Type"))
		require.JSONEq(t, `{"error":"kata MCP endpoint unavailable; see daemon log"}`, response.Body.String())
		require.NotContains(t, response.Body.String(), "missing")
	}
	require.Equal(t, buildLog, logs.String(), "requests must not repeat the startup log")
}

func TestDaemonMCPSelfCallsBypassHTTPProxy(t *testing.T) {
	for _, tt := range []struct {
		name string
		auth config.AuthConfig
	}{
		{"bearer", config.AuthConfig{Token: "daemon-token", TrustPrivateNetwork: true}},
		{"tokenless private network", config.AuthConfig{AllowUnauthenticatedPrivateNetworkWrites: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := clitest.DeploymentHome(t)
			store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
			authorization := ""
			if tt.auth.Token != "" {
				authorization = "Bearer " + tt.auth.Token
			}
			var proxyCalls, daemonCalls atomic.Int64
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				proxyCalls.Add(1)
				http.Error(w, "self-call reached proxy", http.StatusBadGateway)
			}))
			defer proxy.Close()
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				daemonCalls.Add(1)
				if r.URL.Path != "/api/v1/projects" || r.Header.Get("Authorization") != authorization {
					http.Error(w, "unexpected self-call", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"projects":[]}`))
			}))
			defer backend.Close()
			backendURL, err := url.Parse(backend.URL)
			require.NoError(t, err)
			backendAddress := backendURL.Host
			backendURL.Host = "100.64.0.5:7777"
			proxyURL, err := url.Parse(proxy.URL)
			require.NoError(t, err)
			base := http.DefaultTransport.(*http.Transport).Clone()
			defer base.CloseIdleConnections()
			base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address == backendURL.Host {
					address = backendAddress
				}
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
			base.Proxy = func(r *http.Request) (*url.URL, error) {
				if r.URL.Host == backendURL.Host {
					return proxyURL, nil
				}
				return nil, nil
			}
			original := http.DefaultTransport
			http.DefaultTransport = base
			t.Cleanup(func() { http.DefaultTransport = original })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			handler, stopMCP, err := NewDaemonMCPHandler(ctx, store, config.MCPConfig{Actor: "gateway-agent", AllProjects: true}, "test-mcp-token",
				kitdaemon.Endpoint{Network: "tcp", Address: backendURL.Host},
				tt.auth)
			require.NoError(t, err)
			t.Cleanup(stopMCP)
			gateway := httptest.NewServer(handler)
			defer gateway.Close()
			session, err := clitest.NewMCPHTTPTestClient().Connect(ctx, clitest.NewAuthenticatedMCPHTTPTestTransport(gateway.URL+"/mcp"), nil)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()
			loaded, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_load_projects"})
			require.NoError(t, err)
			require.False(t, loaded.IsError, "%v", loaded.Content)
			before := daemonCalls.Load()
			result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_projects", Arguments: map[string]any{}})
			require.NoError(t, err)
			require.Zero(t, proxyCalls.Load(), "self-call reached proxy")
			require.False(t, result.IsError, "%v", result.Content)
			require.Greater(t, daemonCalls.Load(), before)
			require.Empty(t, result.StructuredContent.(map[string]any)["projects"])
		})
	}
}

func TestDaemonMCPProjectScope(t *testing.T) {
	for _, tt := range []struct {
		name, projects, wantError string
		wantProjects              []string
		archiveAlpha              bool
	}{
		{name: "all projects", projects: "all", wantProjects: []string{"alpha", "beta"}},
		{name: "trimmed", projects: `[" alpha "]`, wantProjects: []string{"alpha"}},
		{name: "archived", projects: `["alpha"]`, archiveAlpha: true, wantError: `[mcp] projects: MCP project "alpha" was not found`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := clitest.DeploymentHome(t)
			contents := "[mcp]\nactor = 'gateway-agent'\n"
			if tt.projects == "all" {
				contents += "all_projects = true\n"
			} else {
				contents += "projects = " + tt.projects + "\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(contents), 0o600))
			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			alpha, err := store.CreateProject(t.Context(), "alpha")
			require.NoError(t, err)
			_, err = store.CreateProject(t.Context(), "beta")
			require.NoError(t, err)
			if tt.archiveAlpha {
				_, _, err = store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: alpha.ID, Actor: "gateway-agent"})
				require.NoError(t, err)
			}
			backend := daemon.NewServer(httpd.Config{DB: store, Auth: config.AuthConfig{Token: "daemon-token"}})
			t.Cleanup(func() { require.NoError(t, backend.Close()) })
			rest := httptest.NewServer(backend.Handler())
			t.Cleanup(rest.Close)
			address, err := url.Parse(rest.URL)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			handler, stopMCP, err := NewDaemonMCPHandler(ctx, store, cfg.MCP, "test-mcp-token", kitdaemon.Endpoint{Network: "tcp", Address: address.Host}, config.AuthConfig{Token: "daemon-token"})
			if tt.wantError != "" {
				require.EqualError(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			t.Cleanup(stopMCP)
			gateway := httptest.NewServer(handler)
			t.Cleanup(gateway.Close)
			session, err := clitest.NewMCPHTTPTestClient().Connect(ctx, clitest.NewAuthenticatedMCPHTTPTestTransport(gateway.URL+"/mcp"), nil)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()
			loaded, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_load_projects"})
			require.NoError(t, err)
			require.False(t, loaded.IsError, "%v", loaded.Content)
			result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_projects"})
			require.NoError(t, err)
			require.False(t, result.IsError, "%v", result.Content)
			var names []string
			for _, project := range result.StructuredContent.(map[string]any)["projects"].([]any) {
				names = append(names, project.(map[string]any)["name"].(string))
			}
			require.ElementsMatch(t, tt.wantProjects, names)
		})
	}
}

// A "tcp" wildcard listener is dual-stack, but IPv6-disabled containers have no ::1.
func TestDaemonMCPSelfEndpointUsesIPv4LoopbackForWildcards(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:7777":           "127.0.0.1:7777",
		":7777":                  "127.0.0.1:7777",
		"[::]:7777":              "127.0.0.1:7777",
		"[0:0:0:0:0:0:0:0]:7777": "127.0.0.1:7777",
		"[::1]:7777":             "[::1]:7777",
		"100.64.0.5:7777":        "100.64.0.5:7777",
	} {
		self, err := DaemonMCPSelfEndpoint(kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: listen})
		require.NoError(t, err)
		require.Equal(t, want, self.Address, listen)
	}
}
