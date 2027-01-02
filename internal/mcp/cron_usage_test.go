package mcpserver

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestCronRunUsage(t *testing.T) {
	const uid = "01HAAAAAAAAAAAAAAAAAAAAAAA"

	// The priced total is above 2^53, so a float64 round trip would change it.
	const body = `{"run_uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","state":"partial","sessions":[{"agent":"pi","session_id":"example-session","state":"priced","canonical_session_id":"example-session","cost_microdollars":9007199254740993,"cost_source":"reported"},{"agent":"pi","session_id":"missing-session","state":"not_found"}],"sessions_incomplete":false,"estimated":true,"fetched_at":"2026-08-11T00:00:00Z","cost_microdollars":9007199254740993}`

	connect := func(t *testing.T, version string, usageCalls *int) *sdkmcp.ClientSession {
		t.Helper()
		client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/health" {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "api_schema_version": version})
		})
		longRunning := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/projects/42/cron/runs/"+uid+"/usage" {
				http.NotFound(w, r)
				return
			}
			*usageCalls++
			_, _ = w.Write([]byte(body))
		})
		return connectTestServerWithOptions(t, Options{Client: client, LongRunningClient: longRunning, ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
	}

	t.Run("exact cost", func(t *testing.T) {
		calls := 0
		session := connect(t, "0.100.0", &calls)
		result := cronCall(t, session, "cron_run_usage", map[string]any{"uid": strings.ToLower(uid)})
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		require.Equal(t, 1, calls)
		structured := result.StructuredContent.(map[string]any)
		require.Equal(t, json.Number("9007199254740993"), structured["cost_microdollars"])
		require.Equal(t, json.Number("9007199254740993"), structured["sessions"].([]any)[0].(map[string]any)["cost_microdollars"])
		require.NotContains(t, structured["sessions"].([]any)[1], "cost_microdollars", "an unpriced session must not read as free")

		// Clients reject structured output that its listed schema does not allow.
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		at := slices.IndexFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "kata_cron_run_usage" })
		require.NotEqual(t, -1, at)
		var schema jsonschema.Schema
		require.NoError(t, json.Unmarshal(mustJSON(t, listed.Tools[at].OutputSchema), &schema))
		resolved, err := schema.Resolve(nil)
		require.NoError(t, err)
		var instance any
		require.NoError(t, json.Unmarshal(mustJSON(t, structured), &instance))
		require.NoError(t, resolved.Validate(instance))
	})

	t.Run("source disabled", func(t *testing.T) {
		f := newCronFixture(t) // A real daemon without an AgentsView source.
		result := cronCall(t, f.session, "cron_run_usage", map[string]any{"uid": uid})
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "usage_source_disabled")
	})

	t.Run("old daemon", func(t *testing.T) {
		calls := 0
		session := connect(t, "0.99.0", &calls)
		result := cronCall(t, session, "cron_run_usage", map[string]any{"uid": uid})
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "cron run usage requires daemon API 0.100.0 or newer")
		require.Zero(t, calls)
	})
}
