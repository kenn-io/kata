package mcpserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncSourceSelectionAndVersionGate(t *testing.T) {
	for _, version := range []string{"0.141.0", "0.142.0"} {
		t.Run(version, func(t *testing.T) {
			var queries []string
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/health":
					writeJSON(w, map[string]any{"api_schema_version": version})
				case r.URL.Path == "/api/v1/projects":
					writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "example-project")}})
				case strings.Contains(r.URL.Path, "/issue-sync/"):
					queries = append(queries, r.URL.Query().Get("source_key"))
					writeJSON(w, map[string]any{"binding": map[string]any{"id": 1, "project_id": 1, "provider": "github", "source_key": "github:R_web", "remote_id": "2", "display_name": "web", "enabled": true, "interval_seconds": 300}, "status": map[string]any{"binding_id": 1, "state": "idle"}, "import": map[string]any{}})
				default:
					http.NotFound(w, r)
				}
			})
			h := toolHandlers{options: Options{Client: client, Scope: NewAllScope()}}
			_, _, e1 := h.syncStatus(t.Context(), nil, SyncStatusInput{Project: "example-project", SourceKey: "github:R_web"})
			_, _, e2 := h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "enable", SourceKey: "github:R_web"})
			_, _, e3 := h.syncUpdate(t.Context(), nil, SyncUpdateInput{Project: "example-project", Action: "disable", SourceKey: "github:R_web"})
			_, _, e4 := h.syncOnce(t.Context(), nil, SyncOnceInput{Project: "example-project", SourceKey: "github:R_web"})
			if version == "0.141.0" {
				for _, err := range []error{e1, e2, e3, e4} {
					require.ErrorContains(t, err, "0.142.0")
				}
				require.Empty(t, queries)
			} else {
				for _, err := range []error{e1, e2, e3, e4} {
					require.NoError(t, err)
				}
				require.Equal(t, []string{"github:R_web", "github:R_web", "github:R_web", "github:R_web"}, queries)
			}
		})
	}
}
