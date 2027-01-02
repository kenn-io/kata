package storetest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// Each accepted observation replaces the summary, including session evidence.
func TestCronObservationSessionsKeptThenCleared(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		in := daemontest.AdoptionRun(t, store, project, false)
		server := daemon.NewServer(daemontest.ForwardingTestConfig(httpd.Config{DB: store}))
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		web := httptest.NewServer(server.Handler())
		t.Cleanup(web.Close)
		sessions := []map[string]string{{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000001"}}
		summary := map[string]any{"version": 1, "sessions": sessions, "sessions_incomplete": true}
		observe := func(status string, revision int64, summary map[string]any) map[string]any {
			body, err := json.Marshal(map[string]any{"job_uid": in.JobUID, "definition_event_uid": in.DefinitionEventUID, "actor": "worker", "status": status, "expected_revision": revision, "summary": summary})
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, fmt.Sprintf("%s/api/v1/projects/%d/cron/runs/%s", web.URL, project.ID, in.UID), bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			response, err := web.Client().Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
			var result struct {
				Run struct {
					Summary  map[string]any `json:"summary"`
					Revision int64          `json:"revision"`
				} `json:"run"`
			}
			require.NoError(t, json.Unmarshal(raw, &result))
			in.ExpectedRevision = result.Run.Revision
			return result.Run.Summary
		}
		first := observe("running", in.ExpectedRevision, summary)
		require.Equal(t, true, first["sessions_incomplete"])
		require.Len(t, first["sessions"], 1)
		kept := observe("succeeded", in.ExpectedRevision, summary)
		require.Equal(t, first, kept)
		cleared := observe("succeeded", in.ExpectedRevision, map[string]any{"version": 1})
		require.NotContains(t, cleared, "sessions")
		require.NotContains(t, cleared, "sessions_incomplete")
	})
}
