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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalclient "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemon"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/version"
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
	return startMCPHTTPTestServerWithScope(t, daemonURL, []string{"--all"}, extraArgs...)
}

// startMCPHTTPTestServerWithScope runs `kata mcp serve --http` with the given
// project-scope flags and returns its MCP endpoint.
func startMCPHTTPTestServerWithScope(t *testing.T, daemonURL string, scopeArgs []string, extraArgs ...string) string {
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

	firstLine := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stderrReader)
		if scanner.Scan() {
			firstLine <- scanner.Text()
		}
		for scanner.Scan() {
		}
	}()

	const prefix = "kata mcp: listening on "
	var endpoint string
	select {
	case line := <-firstLine:
		if !strings.HasPrefix(line, prefix) {
			cancel()
			<-done
			t.Fatalf("unexpected MCP listener output %q", line)
		}
		endpoint = strings.TrimPrefix(line, prefix)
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
		case <-time.After(mcpShutdownTimeout + 5*time.Second):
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
	require.NotContains(t, names, "kata_close")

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

// mcpPipeListener serves in-memory connections so a test runs on synctest's
// virtual clock: "the handler has not returned yet" is a settled fact there,
// not a guess about how long to wait.
type mcpPipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newMCPPipeListener() *mcpPipeListener {
	return &mcpPipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *mcpPipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *mcpPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *mcpPipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

// get sends one GET through the listener and reports the transport error.
func (l *mcpPipeListener) get(ctx context.Context) error {
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		select {
		case l.conns <- server:
			return client, nil
		case <-l.closed:
			return nil, net.ErrClosed
		}
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://mcp.example/", nil)
	if err != nil {
		return err
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func TestMCPHTTPStopWaitsForInflightHandlers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMCPPipeListener()
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})
		requestCanceled := make(chan bool, 1)
		server := &http.Server{
			Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				close(started)
				<-release
				requestCanceled <- request.Context().Err() != nil
				close(finished)
				writer.WriteHeader(http.StatusNoContent)
			}),
			ReadHeaderTimeout: 5 * time.Second,
		}
		var withdrawn atomic.Bool
		withdraw := func() error {
			withdrawn.Store(true)
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- runMCPHTTPServer(ctx, server, listener, withdraw) }()

		response := make(chan error, 1)
		go func() { response <- listener.get(t.Context()) }()
		<-started

		cancel()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("server returned before the in-flight handler completed: %v", err)
		default:
		}
		require.True(t, withdrawn.Load(), "the discovery record still advertised a server that had stopped accepting")

		close(release)
		require.NoError(t, <-stopped)
		select {
		case <-finished:
		default:
			t.Fatal("server returned before handler cleanup completed")
		}
		require.True(t, <-requestCanceled, "shutdown must cancel in-flight request contexts")
		require.NoError(t, <-response)
	})
}

// A listener that fails on its own ends the requests in flight at once: the
// server is stopping, and they must not hold it open until the drain deadline.
func TestMCPHTTPListenerFailureCancelsInflightRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMCPPipeListener()
		started := make(chan struct{})
		server := &http.Server{
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				close(started)
				<-request.Context().Done()
			}),
			ReadHeaderTimeout: 5 * time.Second,
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- runMCPHTTPServer(t.Context(), server, listener, func() error { return nil })
		}()
		response := make(chan error, 1)
		go func() { response <- listener.get(t.Context()) }()
		<-started

		require.NoError(t, listener.Close())

		err := <-stopped
		require.ErrorIs(t, err, net.ErrClosed)
		require.NotContains(t, err.Error(), "shutdown also failed", "the in-flight request held the drain to its deadline")
		require.NoError(t, <-response)
	})
}

// mcpStdioHold serves one stdio session over in-memory pipes and calls a tool
// whose body is hold. It returns the channel that receives runMCPStdio's
// result.
func mcpStdioHold(ctx context.Context, t *testing.T, hold func(context.Context)) <-chan error {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "example-server", Version: "v0"}, nil)
	sdkmcp.AddTool(server, &sdkmcp.Tool{Name: "hold"},
		func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ map[string]any) (*sdkmcp.CallToolResult, any, error) {
			hold(ctx)
			return &sdkmcp.CallToolResult{}, nil, nil
		})
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, outputReader) }()
	result := make(chan error, 1)
	go func() {
		result <- runMCPStdio(ctx, server, mcpserver.NewStdioTransport(inputReader, outputWriter))
	}()
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"example-client","version":"v0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hold","arguments":{}}}`,
	} {
		_, err := io.WriteString(inputWriter, line+"\n")
		require.NoError(t, err)
	}
	return result
}

// The SDK lets a request in flight finish before it closes a cancelled
// session, and never cancels it. A stopping server ends the request itself.
func TestMCPStdioCancelEndsTheRequestInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		requestCanceled := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		result := mcpStdioHold(ctx, t, func(ctx context.Context) {
			close(started)
			select {
			case <-ctx.Done():
				close(requestCanceled)
			case <-release:
			}
		})
		<-started

		cancel()
		synctest.Wait()

		select {
		case <-requestCanceled:
		default:
			t.Fatal("the request in flight was not cancelled")
		}
		select {
		case err := <-result:
			require.NoError(t, err)
		default:
			t.Fatal("the server was still running after its request in flight ended")
		}
	})
}

func TestMCPStdioShutdownGivesUpOnARequestThatIgnoresCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		result := mcpStdioHold(ctx, t, func(context.Context) {
			close(started)
			<-release
		})
		<-started

		cancel()
		time.Sleep(mcpShutdownTimeout - time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("the server gave up on the request before the shutdown deadline: %v", err)
		default:
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-result:
			require.ErrorContains(t, err, "MCP stdio session did not stop")
		default:
			t.Fatal("the server was still waiting for the request after the shutdown deadline")
		}
	})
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

// The keepalive renews the daemon only for a server that started; a failed
// startup must not hold an autostarted daemon open.
func TestMCPServeSendsNoKeepaliveWhenStartupFails(t *testing.T) {
	occupied, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	t.Setenv("KATA_MCP_TEST_TOKEN", "example-token")
	for _, tc := range []struct {
		name    string
		args    []string
		failure string
	}{
		{name: "no project scope", args: []string{"mcp", "serve"}, failure: "resolve MCP project scope"},
		{
			name:    "HTTP address in use",
			args:    []string{"mcp", "serve", "--all", "--http", occupied.Addr().String(), "--http-token-env", "KATA_MCP_TEST_TOKEN"},
			failure: "listen for MCP HTTP",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupKataEnv(t)
			t.Setenv("KATA_AUTHOR", "example-agent")
			t.Chdir(t.TempDir())
			var keepalives atomic.Int32
			daemonServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/api/v1/health":
					writer.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(writer,
						`{"ok":true,"api_schema_version":%q,"idle_shutdown":{"timeout":"15m0s","state":"armed"}}`,
						daemon.APISchemaVersion,
					)
				case "/api/v1/ping":
					keepalives.Add(1)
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
			command.SetArgs(tc.args)
			command.SetContext(context.WithValue(t.Context(), internalclient.BaseURLKey{}, daemonServer.URL))

			require.ErrorContains(t, command.Execute(), tc.failure)
			require.Zero(t, keepalives.Load(), "a server that never started must not renew the daemon")
		})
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
