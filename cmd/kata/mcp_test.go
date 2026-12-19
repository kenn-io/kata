package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalclient "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemon"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/version"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPServeProjectModesRejectFlagConflicts(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "allowlist with project", args: []string{"--project", "spoke-project", "mcp", "serve", "--projects", "hub-project"}},
		{name: "allowlist with workspace", args: []string{"--workspace", t.TempDir(), "mcp", "serve", "--projects", "spoke-project"}},
		{name: "all projects with project", args: []string{"--project", "spoke-project", "mcp", "serve", "--all"}},
		{name: "all projects with workspace", args: []string{"--workspace", t.TempDir(), "mcp", "serve", "--all"}},
		{name: "all projects with allowlist", args: []string{"mcp", "serve", "--all", "--projects", "spoke-project"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			command := newRootCmd()
			command.SetArgs(tt.args)
			err := command.Execute()
			require.ErrorContains(t, err, "cannot be combined")
		})
	}
}

func TestMCPServeTokenAdminRequiresAllProjects(t *testing.T) {
	for _, args := range [][]string{
		{"mcp", "serve", "--enable-token-admin"},
		{"--project", "spoke-project", "mcp", "serve", "--enable-token-admin"},
	} {
		command := newRootCmd()
		command.SetArgs(args)
		require.ErrorContains(t, command.Execute(), "--enable-token-admin requires --all")
	}
}

// serveMCPTestHealth answers the startup API version handshake as a current
// daemon so tests can exercise the rest of the fake daemon.
func serveMCPTestHealth(writer http.ResponseWriter, request *http.Request) bool {
	if request.URL.Path != "/api/v1/health" {
		return false
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(writer, `{"ok":true,"api_schema_version":%q}`, daemon.APISchemaVersion)
	return true
}

func startMCPHTTPTestServer(t *testing.T, daemonURL string, extraArgs ...string) string {
	t.Helper()
	return startMCPHTTPTestServerWithScope(t, daemonURL, []string{"--all"}, nil, extraArgs...)
}

// startMCPHTTPTestServerWithScope runs `kata mcp serve --http` with the given
// project-scope flags and returns its MCP endpoint.
func startMCPHTTPTestServerWithScope(t *testing.T, daemonURL string, scopeArgs []string, startupLines *[]string, extraArgs ...string) string {
	t.Helper()
	t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
	command := newRootCmd()
	stderrReader, stderrWriter := io.Pipe()
	command.SetOut(io.Discard)
	command.SetErr(stderrWriter)
	command.SetArgs(append(append([]string{"mcp", "serve"}, scopeArgs...), append([]string{
		"--http", "127.0.0.1:0",
		"--http-token-env", "KATA_MCP_TEST_TOKEN",
	}, extraArgs...)...))
	commandContext, cancel := context.WithCancel(context.WithValue(
		t.Context(), internalclient.BaseURLKey{}, daemonURL,
	))
	command.SetContext(commandContext)
	done := make(chan error, 1)
	go func() {
		done <- command.Execute()
		_ = stderrWriter.Close()
	}()

	const prefix = "kata mcp: listening on "
	type listenerOutput struct {
		endpoint string
		lines    []string
	}
	listening := make(chan listenerOutput, 1)
	go func() {
		scanner := bufio.NewScanner(stderrReader)
		var lines []string
		for scanner.Scan() {
			line := scanner.Text()
			if endpoint, ok := strings.CutPrefix(line, prefix); ok {
				listening <- listenerOutput{endpoint: endpoint, lines: lines}
				for scanner.Scan() {
				}
				return
			}
			lines = append(lines, line)
		}
	}()

	var endpoint string
	select {
	case output := <-listening:
		endpoint = output.endpoint
		if startupLines != nil {
			*startupLines = output.lines
		}
	case err := <-done:
		cancel()
		require.NoError(t, err, "MCP HTTP server exited before listening")
		t.Fatal("MCP HTTP server exited before reporting its endpoint")
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for MCP HTTP listener")
	}

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		// Let the server report its own bounded shutdown error instead of
		// racing a shorter test deadline under load.
		case <-time.After(mcpHTTPShutdownTimeout + 5*time.Second):
			t.Error("MCP HTTP server did not stop after context cancellation")
		}
		_ = stderrReader.Close()
	})
	return endpoint
}

func newMCPHTTPTestClient() *sdkmcp.Client {
	return sdkmcp.NewClient(&sdkmcp.Implementation{
		Name:    "kata-http-test",
		Version: "1.0.0",
	}, nil)
}

func newAuthenticatedMCPHTTPTestTransport(endpoint string) *sdkmcp.StreamableClientTransport {
	httpClient := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		clone := request.Clone(request.Context())
		clone.Header.Set("Authorization", "Bearer test-mcp-token")
		return http.DefaultTransport.RoundTrip(clone)
	})}
	return &sdkmcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}
}

func TestMCPServePublishesTaskToolsInFirstCatalog(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !serveMCPTestHealth(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	session, err := newMCPHTTPTestClient().Connect(t.Context(), newAuthenticatedMCPHTTPTestTransport(endpoint), nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	first, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(first.Tools))
	for _, tool := range first.Tools {
		names = append(names, tool.Name)
	}
	for _, name := range []string{"kata_list", "kata_search", "kata_show", "kata_create", "kata_edit", "kata_load_issue_lifecycle"} {
		require.Contains(t, names, name)
	}
	for _, name := range []string{"kata_close", "kata_projects", "kata_project_create"} {
		require.Contains(t, names, name)
	}

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_load_issue_discovery"})
	require.NoError(t, err)
	require.False(t, result.IsError)
	content, ok := result.StructuredContent.(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, content["loaded"])
	after, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, first.Tools, after.Tools)
}

func TestMCPServeHTTPServesStreamableEndpointAndHealth(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	healthRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		strings.TrimSuffix(endpoint, "/mcp")+"/healthz", nil)
	require.NoError(t, err)
	healthResponse, err := http.DefaultClient.Do(healthRequest)
	require.NoError(t, err)
	t.Cleanup(func() { _ = healthResponse.Body.Close() })
	require.Equal(t, http.StatusOK, healthResponse.StatusCode)

	client := newMCPHTTPTestClient()
	connectContext, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(connectContext, newAuthenticatedMCPHTTPTestTransport(endpoint), nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	tools, err := session.ListTools(connectContext, nil)
	require.NoError(t, err)
	require.NotEmpty(t, tools.Tools)
}

func TestMCPServeHTTPBearerProtectsMCPButNotHealth(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, strings.TrimSuffix(endpoint, "/mcp")+"/healthz", nil)
	require.NoError(t, reqErr)
	healthResponse, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, healthResponse.Body.Close())
	require.Equal(t, http.StatusOK, healthResponse.StatusCode)

	connectContext, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = newMCPHTTPTestClient().Connect(connectContext, &sdkmcp.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
	}, nil)
	require.Error(t, err, "MCP requests without the configured bearer must be rejected")

	session, err := newMCPHTTPTestClient().Connect(
		connectContext,
		newAuthenticatedMCPHTTPTestTransport(endpoint),
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, session.Close())
}

// Native per-request clients share the endpoint with legacy sessions.
func TestMCPServeHTTPPerRequestProtocolListsTools(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"` + currentMCPProtocolVersion + `","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, body)
	require.NoError(t, err)
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer test-mcp-token")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Mcp-Protocol-Version", currentMCPProtocolVersion)
	request.Header.Set("Mcp-Method", "tools/list")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusOK, response.StatusCode)
	var decoded struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&decoded))
	require.Empty(t, decoded.Error)
	require.NotEmpty(t, decoded.Result.Tools)
}

func TestMCPServeHTTPCrossOriginBrowserMutationRejected(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"browser","version":"1.0.0"}}}`)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, body)
	require.NoError(t, err)
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer test-mcp-token")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://attacker.example")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusForbidden, response.StatusCode)
}

func TestMCPServeHTTPLocalhostProtectionRejectsForeignHost(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
	require.NoError(t, err)
	request.Host = "attacker.example"
	request.Header.Set("Authorization", "Bearer test-mcp-token")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusForbidden, response.StatusCode)
}

func TestMCPServeHTTPRejectsLoopbackHostThatDoesNotMatchConfiguredAuthority(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	endpoint := startMCPHTTPTestServer(t, daemon.URL)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(strings.TrimSuffix(endpoint, "/mcp"), "http://"))
	require.NoError(t, err)
	body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"browser","version":"1.0.0"}}}`)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, body)
	require.NoError(t, err)
	request.Host = net.JoinHostPort("localhost", port)
	request.Header.Set("Origin", "http://"+request.Host)
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Authorization", "Bearer test-mcp-token")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusForbidden, response.StatusCode)
}

func TestResolveMCPHTTPTokenLoopbackRequiresBearer(t *testing.T) {
	_, err := resolveMCPHTTPToken("127.0.0.1:8080", "", "", false)
	require.ErrorContains(t, err, "--http-token-env")
}

func TestMCPServeHTTPLoopbackRequiresBearer(t *testing.T) {
	command := newRootCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all", "--http", "127.0.0.1:0"})
	require.ErrorContains(t, command.Execute(), "--http-token-env")
}

func TestRunMCPHTTPServerWaitsForInflightHandlersDuringShutdown(t *testing.T) {
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	server := &http.Server{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			close(finished)
			writer.WriteHeader(http.StatusNoContent)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	serveContext, cancel := context.WithCancel(t.Context())
	serveDone := make(chan error, 1)
	go func() { serveDone <- runMCPHTTPServer(serveContext, server, listener) }()

	requestDone := make(chan error, 1)
	go func() {
		request, requestErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.Addr().String(), nil)
		if requestErr != nil {
			requestDone <- requestErr
			return
		}
		response, requestErr := http.DefaultClient.Do(request)
		if requestErr == nil {
			requestErr = response.Body.Close()
		}
		requestDone <- requestErr
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for HTTP handler to start")
	}
	cancel()
	select {
	case err := <-serveDone:
		t.Fatalf("server returned before its in-flight handler completed: %v", err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; release holds the in-flight handler, so Serve must not return
	}
	close(release)
	require.NoError(t, <-serveDone)
	select {
	case <-finished:
	default:
		t.Fatal("server returned before handler cleanup completed")
	}
	require.NoError(t, <-requestDone)
}

func TestMCPServeHTTPNonLoopbackRequiresToken(t *testing.T) {
	command := newRootCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all", "--http", "0.0.0.0:0"})
	require.ErrorContains(t, command.Execute(), "--http-token-env")
}

func TestMCPServeHTTPNonLoopbackRequiresExplicitPrivateNetworkTrust(t *testing.T) {
	t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
	command := newRootCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{
		"mcp", "serve", "--all", "--http", "0.0.0.0:0",
		"--http-token-env", "KATA_MCP_TEST_TOKEN",
	})
	require.ErrorContains(t, command.Execute(), "--trust-private-network")
}

func TestMCPServeHTTPTrustedPrivateNetworkRejectsPublicAndHostnameBinds(t *testing.T) {
	t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
	for _, address := range []string{"203.0.113.10:8080", "daemon.example:8080"} {
		t.Run(address, func(t *testing.T) {
			_, err := resolveMCPHTTPToken(address, "", "KATA_MCP_TEST_TOKEN", true)
			require.ErrorContains(t, err, "non-public")
		})
	}
}

func TestMCPServeHTTPTrustedPrivateNetworkAllowsPrivateAndWildcardBinds(t *testing.T) {
	t.Setenv("KATA_MCP_TEST_TOKEN", "test-mcp-token")
	for _, address := range []string{"10.0.0.5:8080", "100.64.0.5:8080", "0.0.0.0:8080", "[::]:8080"} {
		t.Run(address, func(t *testing.T) {
			token, err := resolveMCPHTTPToken(address, "", "KATA_MCP_TEST_TOKEN", true)
			require.NoError(t, err)
			require.Equal(t, "test-mcp-token", token)
		})
	}
}

func TestMCPServeHTTPTokenEnvMustBeSet(t *testing.T) {
	t.Setenv("KATA_MCP_MISSING_TOKEN", "")
	command := newRootCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{
		"mcp", "serve", "--all", "--http", "127.0.0.1:0",
		"--http-token-env", "KATA_MCP_MISSING_TOKEN",
	})
	require.ErrorContains(t, command.Execute(), "KATA_MCP_MISSING_TOKEN")
}

func TestMCPServeAllProjectsServesDaemonWideScope(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	var requests int
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		if request.URL.Path == "/api/v1/projects" {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"projects":[]}`)
			return
		}
		requests++
		http.Error(writer, "unexpected project resolution", http.StatusInternalServerError)
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	command.SetIn(bytes.NewReader(nil))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	require.NoError(t, command.Execute())
	require.Zero(t, requests, "daemon-wide startup must not resolve the current workspace")
}

func TestMCPServeRenewsAdvertisedAutostartDaemon(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	keepalive := make(chan struct{}, 1)
	daemonServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/health":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(writer,
				`{"ok":true,"api_schema_version":%q,"idle_shutdown":{"timeout":"15m0s","state":"armed"}}`,
				daemon.APISchemaVersion,
			)
		case "/api/v1/ping":
			assert.Equal(t, "1", request.Header.Get(daemon.IdleKeepaliveHeader))
			keepalive <- struct{}{}
			_, _ = writer.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(daemonServer.Close)

	command := newRootCmd()
	command.SetIn(bytes.NewReader(nil))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemonServer.URL))

	require.NoError(t, command.Execute())
	select {
	case <-keepalive:
	case <-time.After(5 * time.Second):
		t.Fatal("MCP did not send an immediate marked idle keepalive")
	}
}

func TestMCPIdleKeepaliveWaitsAFullIntervalAfterSlowFailure(t *testing.T) {
	var requests atomic.Int32
	var mu sync.Mutex
	var secondCompleted time.Time
	thirdStarted := make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		switch requests.Add(1) {
		case 2:
			time.Sleep(60 * time.Millisecond)
			mu.Lock()
			secondCompleted = time.Now()
			mu.Unlock()
			http.Error(writer, "temporary failure", http.StatusServiceUnavailable)
		case 3:
			thirdStarted <- time.Now()
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)

	cancel := startMCPIdleKeepaliveLoop(t.Context(), server.Client(), server.URL, 25*time.Millisecond)
	t.Cleanup(cancel)
	select {
	case started := <-thirdStarted:
		mu.Lock()
		completed := secondCompleted
		mu.Unlock()
		require.GreaterOrEqual(t, started.Sub(completed), 20*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("third keepalive did not arrive")
	}
}

func TestMCPServeRejectsDaemonBeforeRelationshipPinning(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	var otherRequests int
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/v1/health" {
			_, _ = writer.Write([]byte(`{"ok":true,"api_schema_version":"0.10.0"}`))
			return
		}
		otherRequests++
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	command.SetIn(bytes.NewReader(nil))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	err := command.Execute()
	require.ErrorContains(t, err, "requires daemon API 0.11.0 or newer")
	require.ErrorContains(t, err, "reports 0.10.0")
	require.Zero(t, otherRequests, "an incompatible daemon must be rejected before any MCP traffic")
}

func TestMCPServeDefaultRequiresWorkspaceBinding(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	t.Chdir(t.TempDir())
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		http.NotFound(writer, request)
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	command.SetIn(bytes.NewReader(nil))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	require.ErrorContains(t, command.Execute(), "--all")
}

func TestMCPStorageRootRejectsExplicitLocalProfileBeforeStorageSetup(t *testing.T) {
	home := setupKataEnv(t)
	currentDB := openKataTestDB(t, filepath.Join(home, "kata.db"))
	require.NoError(t, currentDB.Close())

	profileHome := t.TempDir()
	profileDB := openKataTestDB(t, filepath.Join(profileHome, "kata.db"))
	profileUID := profileDB.InstanceUID()
	require.NoError(t, profileDB.Close())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, profileHome, profileUID)), 0600))
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())

	storageRoot := t.TempDir()
	_, err := runCmdOutput(t, nil,
		"--daemon", "work", "mcp", "serve", "--all",
		"--storage-root", storageRoot, "--runtime-dir", t.TempDir())
	ce := requireCLIError(t, err, ExitValidation)
	assert.Contains(t, ce.Message, "host-local")
	assert.Contains(t, ce.Message, "--daemon")
	entries, readErr := os.ReadDir(storageRoot)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "reject the selector before writing host-local storage")
}

func TestParseMCPStorageTargets(t *testing.T) {
	targets, err := parseMCPStorageTargets([]string{"restore=restore.db", "archive=postgres://db.example/kata"})
	require.NoError(t, err)
	require.Equal(t, "restore.db", targets["restore"])
	require.Equal(t, "postgres://db.example/kata", targets["archive"])

	_, err = parseMCPStorageTargets([]string{"restore=one.db", "restore=two.db"})
	require.ErrorContains(t, err, "duplicate")
	_, err = parseMCPStorageTargets([]string{"postgres://user:hunter2@db.example/kata"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "hunter2", "malformed target values may carry credentials and must not be echoed")
}

const currentMCPProtocolVersion = "2026-07-28"

func TestMCPServeSyncOutlivesHandshakeTimeout(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
	savedHandshake := sseHandshakeTimeout
	sseHandshakeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { sseHandshakeTimeout = savedHandshake })
	workspace := t.TempDir()
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		switch request.URL.Path {
		case "/api/v1/projects/resolve":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"project":{"id":42,"name":"spoke-project"}}`))
		case "/api/v1/projects":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"projects":[{"id":42,"uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`))
		case "/api/v1/projects/42/issue-sync/github/once":
			// A sync pass writes nothing, headers included, until it
			// completes; hold past the SSE handshake and request timeouts.
			select {
			case <-request.Context().Done():
				return
			case <-time.After(time.Second):
			}
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{
				"binding": {"id": 1, "project_id": 42, "provider": "github", "source_key": "github:node", "remote_id": "node", "display_name": "example/repo", "enabled": true, "interval_seconds": 900, "created_at": "2026-08-11T00:00:00Z", "updated_at": "2026-08-11T00:00:00Z"},
				"import": {"source": "github", "created": 0, "updated": 0, "unchanged": 0, "comments": 0, "links": 0, "errors": [], "items": []},
				"status": {"binding_id": 1, "project_id": 42, "provider": "github", "state": "idle", "enabled": true, "last_created": 0, "last_updated": 0, "last_unchanged": 0, "last_comments": 0}
			}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	command.SetIn(inputReader)
	command.SetOut(outputWriter)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--workspace", workspace, "mcp", "serve"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	responses := bufio.NewReader(outputReader)
	send := func(id int, method string, params map[string]any) map[string]any {
		t.Helper()
		requestBytes, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		require.NoError(t, err)
		_, err = inputWriter.Write(append(requestBytes, '\n'))
		require.NoError(t, err)
		line, err := responses.ReadBytes('\n')
		require.NoError(t, err)
		var response map[string]any
		require.NoError(t, json.Unmarshal(line, &response))
		require.NotContains(t, response, "error", string(line))
		return response["result"].(map[string]any)
	}

	send(1, "server/discover", map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    currentMCPProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}})
	send(2, "tools/call", map[string]any{"name": "kata_load_sync", "arguments": map[string]any{}})
	result := send(3, "tools/call", map[string]any{"name": "kata_sync_once", "arguments": map[string]any{}})
	require.NotEqual(t, true, result["isError"],
		"a sync pass whose headers arrive late must not be aborted by a response-header timeout: %v", result)
	structured := result["structuredContent"].(map[string]any)
	require.Equal(t, "idle", structured["status"].(map[string]any)["state"])

	require.NoError(t, inputWriter.Close())
	require.NoError(t, <-done)
}

func TestMCPServeEventWaitOutlivesDefaultClientTimeout(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	t.Setenv("KATA_HTTP_TIMEOUT", "500ms")
	workspace := t.TempDir()
	var streamOpened, streamCanceled atomic.Bool
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		switch request.URL.Path {
		case "/api/v1/projects/resolve":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"project":{"id":42,"name":"spoke-project"}}`))
		case "/api/v1/projects":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"projects":[{"id":42,"uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`))
		case "/api/v1/events/stream":
			// Send SSE headers immediately, then hold the stream open with
			// no events past the default client timeout.
			streamOpened.Store(true)
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
			streamCanceled.Store(true)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	command.SetIn(inputReader)
	command.SetOut(outputWriter)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--workspace", workspace, "mcp", "serve"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	responses := bufio.NewReader(outputReader)
	send := func(id int, method string, params map[string]any) map[string]any {
		t.Helper()
		requestBytes, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		require.NoError(t, err)
		_, err = inputWriter.Write(append(requestBytes, '\n'))
		require.NoError(t, err)
		line, err := responses.ReadBytes('\n')
		require.NoError(t, err)
		var response map[string]any
		require.NoError(t, json.Unmarshal(line, &response))
		require.NotContains(t, response, "error", string(line))
		return response["result"].(map[string]any)
	}

	send(1, "server/discover", map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    currentMCPProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}})
	send(2, "tools/call", map[string]any{"name": "kata_load_activity", "arguments": map[string]any{}})
	result := send(3, "tools/call", map[string]any{
		"name":      "kata_events",
		"arguments": map[string]any{"mode": "wait", "wait_seconds": 1},
	})
	require.True(t, streamOpened.Load(), "event wait must open the event stream")
	require.NotEqual(t, true, result["isError"], "%v", result)
	structured := result["structuredContent"].(map[string]any)
	require.Equal(t, true, structured["timed_out"],
		"an event wait longer than the default client timeout must reach its own deadline")

	require.NoError(t, inputWriter.Close())
	require.NoError(t, <-done)
	daemon.Close()
	require.True(t, streamCanceled.Load(), "event wait must cancel the stream when wait_seconds expires")
}

func mcpTestSender(t *testing.T, inputWriter io.Writer, responses *bufio.Reader) func(int, string, map[string]any) map[string]any {
	return func(id int, method string, params map[string]any) map[string]any {
		t.Helper()
		requestBytes, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		require.NoError(t, err)
		_, err = inputWriter.Write(append(requestBytes, '\n'))
		require.NoError(t, err)
		line, err := responses.ReadBytes('\n')
		require.NoError(t, err)
		var response map[string]any
		require.NoError(t, json.Unmarshal(line, &response))
		require.NotContains(t, response, "error", string(line))
		return response["result"].(map[string]any)
	}
}

func TestMCPServeOrdinaryRequestsUseDefaultClientTimeout(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	var requestCanceled atomic.Bool
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		if request.URL.Path != "/api/v1/instance" {
			http.NotFound(writer, request)
			return
		}
		select {
		case <-request.Context().Done():
			requestCanceled.Store(true)
			return
		case <-time.After(time.Second):
			http.Error(writer, "delayed daemon response", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(daemon.Close)

	command := newRootCmd()
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	command.SetIn(inputReader)
	command.SetOut(outputWriter)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"mcp", "serve", "--all"})
	commandContext, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	t.Cleanup(cancel)
	command.SetContext(context.WithValue(commandContext, internalclient.BaseURLKey{}, daemon.URL))

	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	responses := bufio.NewReader(outputReader)
	send := mcpTestSender(t, inputWriter, responses)

	send(1, "server/discover", map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    currentMCPProtocolVersion,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}})
	send(2, "tools/call", map[string]any{"name": "kata_load_system", "arguments": map[string]any{}})
	result := send(3, "tools/call", map[string]any{"name": "kata_system", "arguments": map[string]any{}})
	require.Equal(t, true, result["isError"], "%v", result)
	require.NotContains(t, fmt.Sprint(result), "delayed daemon response",
		"ordinary daemon requests must time out before the delayed server response")

	require.NoError(t, inputWriter.Close())
	require.NoError(t, <-done)
	daemon.Close()
	require.True(t, requestCanceled.Load(), "ordinary daemon requests must cancel on the configured client timeout")
}

func TestMCPServeBindsProjectAndUsesStdoutOnlyForProtocol(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	workspace := t.TempDir()
	var resolved bool
	var cataloged bool
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if serveMCPTestHealth(writer, request) {
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/v1/projects/42/cron/capabilities":
			_, _ = io.WriteString(writer, `{"project_uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","event_features":[],"usage":{"source":"none"}}`)
		case "/api/v1/projects/resolve":
			resolved = true
			_, _ = writer.Write([]byte(`{"project":{"id":42,"name":"spoke-project"}}`))
		case "/api/v1/projects":
			cataloged = true
			_, _ = writer.Write([]byte(`{"projects":[{"id":42,"uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(daemon.Close)

	request := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "server/discover",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    currentMCPProtocolVersion,
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	}
	requestBytes, err := json.Marshal(request)
	require.NoError(t, err)

	command := newRootCmd()
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	var stderr bytes.Buffer
	command.SetIn(inputReader)
	command.SetOut(outputWriter)
	command.SetErr(&stderr)
	command.SetArgs([]string{"--workspace", workspace, "mcp", "serve"})
	command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemon.URL))

	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	_, err = inputWriter.Write(append(requestBytes, '\n'))
	require.NoError(t, err)
	protocolLine, err := bufio.NewReader(outputReader).ReadBytes('\n')
	require.NoError(t, err)
	require.NoError(t, inputWriter.Close())
	require.NoError(t, <-done)
	rest, err := io.ReadAll(outputReader)
	require.NoError(t, err)
	require.True(t, resolved)
	require.True(t, cataloged)
	require.Empty(t, stderr.String())
	require.Empty(t, rest, "stdout must contain protocol messages only")
	var response struct {
		Result struct {
			SupportedVersions []string `json:"supportedVersions"`
			Meta              struct {
				ServerInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"io.modelcontextprotocol/serverInfo"`
			} `json:"_meta"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(protocolLine, &response))
	require.NotEmpty(t, response.Result.SupportedVersions)
	require.Contains(t, response.Result.SupportedVersions, currentMCPProtocolVersion)
	require.Equal(t, "kata", response.Result.Meta.ServerInfo.Name)
	require.Equal(t, version.Version, response.Result.Meta.ServerInfo.Version)
}

// The standalone server exposes usage only for the advertised source.
func TestMCPCronUsage(t *testing.T) {
	for _, tc := range []struct {
		name, source                                   string
		catalogFailure, capabilityFailure, empty, warn bool
	}{
		{name: "agentsview", source: "agentsview"},
		{name: "none", source: "none"},
		{name: "empty scope", empty: true, warn: true},
		{name: "catalog failure", catalogFailure: true, warn: true},
		{name: "capability failure", capabilityFailure: true, warn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupKataEnv(t)
			t.Setenv("KATA_AUTHOR", "example-agent")
			const secret = "fixture-secret-do-not-log"
			t.Setenv("KATA_AUTH_TOKEN", secret)
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, mcpserver.CronUsageAPIFloor)
				case "/api/v1/projects":
					if tc.catalogFailure {
						http.Error(w, secret, http.StatusInternalServerError)
					} else if tc.empty {
						_, _ = io.WriteString(w, `{"projects":[]}`)
					} else {
						_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
					}
				case "/api/v1/projects/42/cron/capabilities":
					if tc.capabilityFailure {
						http.Error(w, secret, http.StatusForbidden)
					} else {
						_, _ = fmt.Fprintf(w, `{"project_uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","event_features":[],"usage":{"source":%q}}`, tc.source)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(daemon.Close)
			var lines []string
			endpoint := startMCPHTTPTestServerWithScope(t, daemon.URL, []string{"--all"}, &lines)
			session, err := newMCPHTTPTestClient().Connect(t.Context(), newAuthenticatedMCPHTTPTestTransport(endpoint), nil)
			require.NoError(t, err)
			defer func() { _ = session.Close() }()
			loaded, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_load_cron", Arguments: map[string]any{}})
			require.NoError(t, err)
			require.False(t, loaded.IsError)
			tools, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			found := slices.ContainsFunc(tools.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "kata_cron_run_usage" })
			require.Equal(t, tc.source == "agentsview", found)
			require.True(t, slices.ContainsFunc(tools.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "kata_cron_runs" }))
			diagnostic := strings.ToLower(strings.Join(lines, "\n"))
			require.NotContains(t, diagnostic, secret)
			require.NotContains(t, diagnostic, strings.ToLower(daemon.URL))
			if tc.warn {
				require.Contains(t, diagnostic, "cron")
				require.Contains(t, diagnostic, "usage")
				require.Contains(t, diagnostic, "load cron")
			} else {
				require.NotContains(t, diagnostic, "usage")
			}
		})
	}
}

func TestMCPCronUsageSkipsForbiddenProject(t *testing.T) {
	var paths []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","name":"first","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"},{"id":43,"uid":"01HCCCCCCCCCCCCCCCCCCCCCCC","name":"second","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
		case "/api/v1/projects/42/cron/capabilities":
			http.Error(w, `{"error":{"code":"forbidden","message":"forbidden"}}`, http.StatusForbidden)
		case "/api/v1/projects/43/cron/capabilities":
			_, _ = io.WriteString(w, `{"project_uid":"01HCCCCCCCCCCCCCCCCCCCCCCC","event_features":[],"usage":{"source":"agentsview"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	require.True(t, resolveMCPCronUsage(t.Context(), io.Discard, mcpserver.NewAllScope(), client))
	require.Len(t, paths, 3)
}

func TestMCPCronUsageSkipsMoreThanFiveForbiddenProjects(t *testing.T) {
	var paths []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects" {
			_, _ = io.WriteString(w, `{"projects":[`)
			for i := 1; i <= 6; i++ {
				if i > 1 {
					_, _ = io.WriteString(w, ",")
				}
				_, _ = fmt.Fprintf(w, `{"id":%d,"uid":"01HBBBBBBBBBBBBBBBBBBBBBB%d","name":"project-%d","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}`, i, i, i)
			}
			_, _ = io.WriteString(w, `]}`)
			return
		}
		if r.URL.Path == "/api/v1/projects/6/cron/capabilities" {
			_, _ = io.WriteString(w, `{"project_uid":"01HBBBBBBBBBBBBBBBBBBBBBB6","event_features":[],"usage":{"source":"agentsview"}}`)
			return
		}
		http.Error(w, `{"error":{"code":"forbidden","message":"forbidden"}}`, http.StatusForbidden)
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	require.True(t, resolveMCPCronUsage(t.Context(), io.Discard, mcpserver.NewAllScope(), client))
	require.Len(t, paths, 7)
}

func TestMCPCronUsageStartupDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, projects, capabilities string
		status                       int
		want                         bool
		wantRequests                 int
	}{
		{name: "no projects", projects: `{"projects":[]}`, wantRequests: 1},
		{name: "capability failure", projects: `{"projects":[{"id":42,"uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`, status: http.StatusForbidden, wantRequests: 2},
		{name: "catalog failure", status: http.StatusInternalServerError, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/projects" && tc.projects != "" {
					_, _ = io.WriteString(w, tc.projects)
					return
				}
				if r.URL.Path == "/api/v1/projects/42/cron/capabilities" && tc.capabilities != "" {
					_, _ = io.WriteString(w, tc.capabilities)
					return
				}
				http.Error(w, `{"error":{"code":"forbidden","message":"fixture failure"}}`, tc.status)
			}))
			t.Cleanup(daemon.Close)
			client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
			require.NoError(t, err)
			got := resolveMCPCronUsage(t.Context(), io.Discard, mcpserver.NewAllScope(), client)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantRequests, requests)
		})
	}
	project := mcpserver.ProjectIdentity{ID: 42, UID: "01HBBBBBBBBBBBBBBBBBBBBBBB", Name: "spoke-project"}
	bound, err := mcpserver.NewBoundScope(project)
	require.NoError(t, err)
	allowlist, err := mcpserver.NewAllowlistScope([]mcpserver.ProjectIdentity{project})
	require.NoError(t, err)
	for name, scope := range map[string]*mcpserver.Scope{"bound": bound, "allowlist": allowlist} {
		t.Run(name, func(t *testing.T) {
			var paths []string
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/api/v1/projects/42/cron/capabilities" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, `{"project_uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","event_features":[],"usage":{"source":"agentsview"}}`)
			}))
			t.Cleanup(daemon.Close)
			client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
			require.NoError(t, err)
			require.True(t, resolveMCPCronUsage(t.Context(), io.Discard, scope, client))
			require.Equal(t, []string{"/api/v1/projects/42/cron/capabilities"}, paths)
		})
	}
}

func TestMCPCronUsageRefreshStandalone(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_AUTHOR", "example-agent")
	var state atomic.Int32 // 0: no projects, 1: enabled, 2: disabled
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, mcpserver.CronUsageAPIFloor)
		case "/api/v1/projects":
			if state.Load() == 0 {
				_, _ = io.WriteString(w, `{"projects":[]}`)
			} else {
				_, _ = io.WriteString(w, `{"projects":[{"id":42,"uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","name":"spoke-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
			}
		case "/api/v1/projects/42/cron/capabilities":
			source := "none"
			if state.Load() == 1 {
				source = "agentsview"
			}
			_, _ = fmt.Fprintf(w, `{"project_uid":"01HBBBBBBBBBBBBBBBBBBBBBBB","event_features":[],"usage":{"source":%q}}`, source)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	endpoint := startMCPHTTPTestServerWithScope(t, daemon.URL, []string{"--all"}, nil)
	connect := func() *sdkmcp.ClientSession {
		t.Helper()
		session, err := newMCPHTTPTestClient().Connect(t.Context(), newAuthenticatedMCPHTTPTestTransport(endpoint), nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	check := func(session *sdkmcp.ClientSession, want bool) {
		t.Helper()
		loaded, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_load_cron", Arguments: map[string]any{}})
		require.NoError(t, err)
		require.False(t, loaded.IsError)
		tools, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, want, slices.ContainsFunc(tools.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "kata_cron_run_usage" }))
	}
	first := connect()
	check(first, false)
	state.Store(1)
	check(first, true)
	state.Store(2)
	second := connect()
	tools, err := second.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.NotContains(t, func() []string {
		names := make([]string, 0, len(tools.Tools))
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		return names
	}(), "kata_cron_run_usage")
	check(second, false)
}
