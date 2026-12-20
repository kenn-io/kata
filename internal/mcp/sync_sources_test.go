package mcpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestSyncAddSourceThroughTransport(t *testing.T) {
	var requests int
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.147.0"})
		case r.URL.Path == "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
		case strings.Contains(r.URL.Path, "/issue-sync/"):
			requests++
			require.Equal(t, "true", r.URL.Query().Get("add_source"))
			writeJSON(w, map[string]any{"binding": map[string]any{}, "status": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	})
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_sync_update", Arguments: map[string]any{"project": "example-project", "provider": "github", "action": "enable", "add_source": true}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Equal(t, 1, requests)
}

func TestSyncSourceRejectsBlankSelectors(t *testing.T) {
	for _, selector := range []string{`""`, `"   "`} {
		t.Run(selector, func(t *testing.T) {
			var syncRequests, probes int
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case r.URL.Path == "/api/v1/health":
					probes++
					writeJSON(w, map[string]any{"api_schema_version": "0.147.0"})
				case strings.Contains(r.URL.Path, "/issue-sync/"):
					syncRequests++
					writeJSON(w, map[string]any{"status": map[string]any{}, "binding": map[string]any{}, "import": map[string]any{}})
				default:
					http.NotFound(w, r)
				}
			})
			h := toolHandlers{options: Options{Client: client, Scope: NewAllScope()}}
			var status SyncStatusInput
			var update SyncUpdateInput
			var once SyncOnceInput
			payload := []byte(`{"project":"example-project","action":"disable","source_key":` + selector + `}`)
			require.NoError(t, json.Unmarshal(payload, &status))
			require.NoError(t, json.Unmarshal(payload, &update))
			require.NoError(t, json.Unmarshal(payload, &once))
			_, _, e1 := h.syncStatus(t.Context(), nil, status)
			_, _, e2 := h.syncUpdate(t.Context(), nil, update)
			_, _, e3 := h.syncOnce(t.Context(), nil, once)
			update.Action = "enable"
			_, _, e4 := h.syncUpdate(t.Context(), nil, update)
			for _, err := range []error{e1, e2, e3, e4} {
				require.ErrorContains(t, err, "source_key must not be empty")
			}
			require.Zero(t, syncRequests)
			require.Zero(t, probes)
		})
	}
}

func TestScopedSyncEnableRejectsBeforeSourceProbe(t *testing.T) {
	var requests int
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	})
	scope, err := NewAllowlistScope([]ProjectIdentity{{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "example-project"}})
	require.NoError(t, err)
	h := toolHandlers{options: Options{Client: client, Scope: scope}}
	key := "github:R_web"
	_, _, err = h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "enable", SourceKey: &key})
	require.ErrorContains(t, err, "requires the --all daemon-wide scope")
	require.Zero(t, requests)
}

func TestSyncSourceSelectionAndVersionGate(t *testing.T) {
	for _, version := range []string{"0.146.0", "0.147.0"} {
		t.Run(version, func(t *testing.T) {
			sourceKey := "github:R_web"
			var queries []string
			var hasKey []bool
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/health":
					writeJSON(w, map[string]any{"api_schema_version": version})
				case r.URL.Path == "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case strings.Contains(r.URL.Path, "/issue-sync/"):
					queries = append(queries, r.URL.Query().Get("source_key"))
					hasKey = append(hasKey, r.URL.Query().Has("source_key"))
					writeJSON(w, map[string]any{"binding": map[string]any{"id": 1, "project_id": 1, "provider": "github", "source_key": "github:R_web", "remote_id": "2", "display_name": "web", "enabled": true, "interval_seconds": 300}, "status": map[string]any{"binding_id": 1, "state": "idle"}, "import": map[string]any{}})
				default:
					http.NotFound(w, r)
				}
			})
			h := toolHandlers{options: Options{Client: client, Scope: NewAllScope()}}
			_, _, e1 := h.syncStatus(t.Context(), nil, SyncStatusInput{Project: "example-project", SourceKey: &sourceKey})
			_, _, e2 := h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "enable", SourceKey: &sourceKey})
			_, _, e3 := h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "disable", SourceKey: &sourceKey})
			_, _, e4 := h.syncOnce(t.Context(), nil, SyncOnceInput{Project: "example-project", SourceKey: &sourceKey})
			if version == "0.146.0" {
				for _, err := range []error{e1, e2, e3, e4} {
					require.ErrorContains(t, err, "0.147.0")
				}
				require.Empty(t, queries)
			} else {
				for _, err := range []error{e1, e2, e3, e4} {
					require.NoError(t, err)
				}
				require.Equal(t, []string{"github:R_web", "github:R_web", "github:R_web", "github:R_web"}, queries)
			}
			queries = nil
			hasKey = nil
			_, _, e1 = h.syncStatus(t.Context(), nil, SyncStatusInput{Project: "example-project"})
			_, _, e2 = h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "enable"})
			_, _, e3 = h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "disable"})
			_, _, e4 = h.syncOnce(t.Context(), nil, SyncOnceInput{Project: "example-project"})
			for _, err := range []error{e1, e2, e3, e4} {
				require.NoError(t, err)
			}
			require.Equal(t, []string{"", "", "", ""}, queries)
			require.Equal(t, []bool{false, false, false, false}, hasKey)
		})
	}
}

func TestSyncAddSourceVersionGate(t *testing.T) {
	for _, version := range []string{"0.146.0", "0.147.0"} {
		t.Run(version, func(t *testing.T) {
			var requests int
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/health":
					writeJSON(w, map[string]any{"api_schema_version": version})
				case r.URL.Path == "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case strings.Contains(r.URL.Path, "/issue-sync/"):
					requests++
					require.Equal(t, "true", r.URL.Query().Get("add_source"))
					writeJSON(w, map[string]any{"binding": map[string]any{}, "status": map[string]any{}})
				default:
					http.NotFound(w, r)
				}
			})
			h := toolHandlers{options: Options{Client: client, Scope: NewAllScope()}}
			_, _, err := h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "enable", AddSource: true})
			if version == "0.146.0" {
				require.ErrorContains(t, err, "0.147.0")
				require.Zero(t, requests)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, requests)
			}
		})
	}
	var requests int
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	})
	h := toolHandlers{options: Options{Client: client, Scope: NewAllScope()}}
	key := "github:R_web"
	for _, input := range []SyncUpdateInput{
		{Action: "disable", AddSource: true},
		{Action: "enable", AddSource: true, SourceKey: &key},
	} {
		_, _, err := h.syncUpdate(t.Context(), nil, input)
		require.ErrorContains(t, err, "add_source requires enable")
	}
	require.Zero(t, requests)
}
