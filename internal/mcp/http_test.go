package mcpserver

import (
	"context"
	"net"
	"net/http"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestHTTPHandlerHostPolicy(t *testing.T) {
	_, client := newRecordingDaemon(t)
	server, err := New(Options{Client: client, Scope: boundTestScope(t), Actor: "example-agent", Version: "test", Events: true})
	require.NoError(t, err)
	selector := func(*http.Request) *sdkmcp.Server { return server }
	for disable, want := range map[bool]int{false: http.StatusForbidden, true: http.StatusOK} {
		request := currentRequest("server/discover", "", eventsRPC("server/discover", ""))
		request = request.WithContext(context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}))
		request.Host = "daemon.example"
		recorder, _ := serve(NewHTTPHandler(selector, selector, HTTPOptions{DisableLocalhostProtection: disable}), request)
		require.Equal(t, want, recorder.Code, recorder.Body.String())
	}
}

func TestDottedToolCallOverHTTP(t *testing.T) {
	_, client := newRecordingDaemon(t)
	handler := newTestHTTPHandler(t, client, boundTestScope(t))
	t.Run("current", func(t *testing.T) {
		request := currentRequest("tools/call", "kata.skills", eventsRPC("tools/call", `"name":"kata.skills","arguments":{}`))
		recorder, wire := serve(handler, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.NotContains(t, wire, "error")
		require.Contains(t, wire, "result")
	})
	t.Run("legacy", func(t *testing.T) {
		init := currentRequest("initialize", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`)
		init.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		init.Header.Del("Mcp-Method")
		recorder, _ := serve(handler, init)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		session := recorder.Header().Get("Mcp-Session-Id")
		require.NotEmpty(t, session)
		request := currentRequest("tools/call", "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"kata.skills","arguments":{}}}`)
		request.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		request.Header.Del("Mcp-Method")
		request.Header.Set("Mcp-Session-Id", session)
		recorder, _ = serve(handler, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `"result"`)
	})
}
