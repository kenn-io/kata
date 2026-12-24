package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPSearchForwardsBlocked(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/search") {
			writeJSON(w, map[string]any{
				"query":    "artifact",
				"mode":     "lexical",
				"complete": true,
				"results": []map[string]any{
					{
						"issue": map[string]any{
							"id": 1, "uid": "uid-blk1", "project_id": 42, "short_id": "blk1",
							"title": "Publish artifact", "status": "open", "author": "alice",
							"revision": 2, "updated_at": "2026-01-01T00:00:00Z", "created_at": "2026-01-01T00:00:00Z",
						},
						"blocked":    true,
						"score":      1.5,
						"matched_in": []string{"title"},
					},
					{
						"issue": map[string]any{
							"id": 2, "uid": "uid-rdy2", "project_id": 42, "short_id": "rdy2",
							"title": "Verify artifact", "status": "open", "author": "alice",
							"revision": 1, "updated_at": "2026-01-01T00:00:00Z", "created_at": "2026-01-01T00:00:00Z",
						},
						"score":      1.0,
						"matched_in": []string{"title"},
					},
				},
			})
			return
		}
		_, _ = w.Write(daemonResponse(r))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "kata_search",
		Arguments: map[string]any{"query": "artifact"},
	})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))

	var out struct {
		Results []struct {
			Issue map[string]any `json:"issue"`
		} `json:"results"`
	}
	raw, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Results, 2)
	assert.Equal(t, true, out.Results[0].Issue["blocked"])
	assert.NotContains(t, out.Results[1].Issue, "blocked")
}
