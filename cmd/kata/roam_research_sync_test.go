package main

import (
	"encoding/json"
	"net/http"
	"path"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRoamResearchSyncCommands(t *testing.T) {
	const endpoint = "http://127.0.0.1:4000/mcp"
	cfg := map[string]any{"graph": "notes", "transport": "mcp", "endpoint": endpoint}
	env, dir := notionCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.URL.Path, "/issue-sync/roam-research/")
		action := path.Base(r.URL.Path)
		var request map[string]any
		if action == "enable" || action == "link" || action == "unlink" {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		}
		switch action {
		case "enable":
			assert.Equal(t, "2m", request["interval"])
			assert.Equal(t, "outbound", request["status_sync"])
			assert.Equal(t, cfg, request["config"])
		case "link", "unlink":
			assert.Equal(t, "ab12", request["issue_ref"])
			if action == "link" {
				assert.Equal(t, "ab_C-d", request["external_id"])
			} else {
				assert.NotContains(t, request, "external_id")
			}
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"provider": "roam-research", "issue_ref": "ab12", "issue_uid": "01ARZ3NDEKTSV4RRFFQ69G5FAW",
				"source_key": "roam-research:notes", "external_id": "ab_C-d", "result": action + "ed",
			}))
			return
		case "once", "disable", "status":
		default:
			t.Errorf("unexpected action %q", action)
		}
		out := cliNotionResponse()
		b := out["binding"].(map[string]any)
		b["provider"], b["source_key"], b["remote_id"], b["config"] = "roam-research", "roam-research:notes", "notes", cfg
		status := out["status"].(map[string]any)
		status["provider"], status["status_sync"], status["last_error"] = "roam-research", "outbound", "block missing"
		assert.NoError(t, json.NewEncoder(w).Encode(out))
	})
	require.Contains(t, runCLI(t, env, dir, "sync", "roam-research", "enable", "--graph", "notes", "--transport", "mcp", "--endpoint", endpoint, "--status-sync", "outbound", "--interval", "2m"), "Roam Research sync enabled")
	linked := runCLI(t, env, dir, "sync", "roam-research", "link", "ab12", "ab_C-d")
	require.Contains(t, linked, "ab_C-d")
	require.Contains(t, linked, "next close or reopen")
	require.Contains(t, runCLI(t, env, dir, "--agent", "sync", "roam-research", "link", "ab12", "ab_C-d"), "initial_sync=false")
	status := runCLI(t, env, dir, "sync", "roam-research", "status")
	for _, field := range []string{"Roam graph: notes", "Transport: mcp", "Endpoint: " + endpoint, "Status sync: outbound", "block missing"} {
		require.Contains(t, status, field)
	}
	require.NotContains(t, status, "Title prefix")
	require.Contains(t, runCLI(t, env, dir, "--agent", "sync", "roam-research", "once"), "OK roam-research-sync action=once")
	require.Contains(t, runCLI(t, env, dir, "--json", "sync", "roam-research", "unlink", "ab12"), `"unlinked"`)
	require.Contains(t, runCLI(t, env, dir, "sync", "roam-research", "disable"), "Roam Research sync disabled")
	for _, args := range [][]string{{"enable", "--status-sync", "two-way"}, {"enable", "--transport", "cloud"}, {"link", "ab12", "../uid"}, {"publish", "ab12"}} {
		_, _, err := runCLIWithErr(t, env, dir, append([]string{"sync", "roam-research"}, args...)...)
		require.Error(t, err, "%v", args)
	}
}
