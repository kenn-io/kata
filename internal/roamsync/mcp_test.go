package roamsync

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

func TestMCPWriteStatus(t *testing.T) {
	for _, scenario := range []string{"ok", "read error", "scope", "disconnect", "locked", "lost update", "invalid update", "unknown update", "plain update"} {
		t.Run(scenario, func(t *testing.T) {
			var handshakes, reads, writes atomic.Int32
			var admitted atomic.Bool
			server := mcp.NewServer(&mcp.Implementation{Name: "test-roam", Version: "1"}, nil)
			for _, name := range []string{"datalog_query", "update_block"} {
				server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					var args map[string]any
					assert.NoError(t, json.Unmarshal(req.Params.Arguments, &args))
					assert.Equal(t, "notes", args["graph"])
					payload := `{"success":true}`
					if name == "datalog_query" {
						reads.Add(1)
						assert.Equal(t, []any{"ab_C-12"}, args["inputs"])
						assert.Contains(t, args["query"], ":block/string")
						if scenario == "locked" {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"error":{"code":"INTERNAL_ERROR","message":"private"}}`}}}, nil
						}
						if scenario == "scope" {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"error":{"code":"INSUFFICIENT_SCOPE","message":"private"}}`}}}, nil
						}
						if scenario == "read error" {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "private"}}}, nil
						}
						payload = `[["{{TODO}} ((ref))",100]]`
						if writes.Load() > 0 {
							payload = `[["{{DONE}} ((ref))",101]]`
						}
					} else {
						assert.True(t, admitted.Load())
						assert.Equal(t, map[string]any{"graph": "notes", "uid": "ab_C-12", "string": "{{DONE}} ((ref))"}, args)
						writes.Add(1)
						var failure string
						switch scenario {
						case "lost update":
							failure = `{"error":{"code":"CONNECTION_FAILED","message":"private"}}`
						case "invalid update":
							failure = `{"error":{"code":"VALIDATION_ERROR","message":"private"}}`
						case "unknown update":
							failure = `{"error":{"code":"UNKNOWN","message":"private"}}`
						case "plain update":
							failure = "private"
						}
						if failure != "" {
							return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: failure}}}, nil
						}
					}
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: payload}}}, nil
				})
			}
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/mcp", r.URL.Path)
				assert.Equal(t, "Bearer test-bearer", r.Header.Get("Authorization"))
				if r.Method == http.MethodPost {
					raw, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var rpc struct {
						Method string
						Params struct{ Name string }
					}
					assert.NoError(t, json.Unmarshal(raw, &rpc))
					if rpc.Method == "initialize" || rpc.Method == "server/discover" {
						handshakes.Add(1)
					}
					if rpc.Params.Name == "update_block" && scenario == "disconnect" {
						h.ServeHTTP(httptest.NewRecorder(), r)
						panic(http.ErrAbortHandler)
					}
				}
				h.ServeHTTP(w, r)
			}))
			t.Cleanup(s.Close)
			run := testRun(t, s.URL+"/mcp", "mcp")
			obs, err := run.WriteStatus(t.Context(), testMapping(), "closed", func() error {
				assert.GreaterOrEqual(t, handshakes.Load(), int32(2), "the write handshake must finish before admission")
				admitted.Store(true)
				return nil
			})
			var failure *issuesync.StatusError
			switch scenario {
			case "locked", "lost update", "invalid update":
				require.ErrorAs(t, err, &failure)
				require.Equal(t, scenario == "lost update", failure.Ambiguous)
				require.Equal(t, scenario != "invalid update", failure.RetryAfter > 0)
				require.NotContains(t, err.Error(), "private")
			case "scope":
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.AuthFailure)
				require.Positive(t, failure.RetryAfter)
				require.NotContains(t, err.Error(), "private")
			case "read error":
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.Ambiguous)
				require.Zero(t, failure.RetryAfter)
				require.NotContains(t, err.Error(), "private")
				require.Zero(t, writes.Load())
			case "disconnect", "unknown update", "plain update":
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.Ambiguous)
				require.NotContains(t, err.Error(), "private")
				require.EqualValues(t, 1, writes.Load())
			default:
				require.NoError(t, err)
				require.Equal(t, "closed", obs.Status)
				require.EqualValues(t, 101, obs.Version.UnixMilli())
				require.EqualValues(t, 2, reads.Load())
				require.EqualValues(t, 1, writes.Load())
			}
		})
	}
}

func TestMCPHandshakeDiagnostic(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"private"}}`)
	}))
	t.Cleanup(s.Close)
	_, err := testRun(t, s.URL+"/mcp", "mcp").ReadStatus(t.Context(), testMapping())
	require.ErrorContains(t, err, "MCP")
	require.NotContains(t, err.Error(), "private")
}
