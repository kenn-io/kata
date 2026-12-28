package kata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestIssuePublishServiceStartupAllProviders(t *testing.T) {
	upstream := testenv.InstallPublicationUpstream(t)
	for _, provider := range []string{"github", "notion", "linear", "plane", "ticktick", "todoist", "twenty"} {
		t.Run(provider, func(t *testing.T) {
			// Providers pace their requests, so run them on a fake clock. A network
			// server would stop that clock, so call the handler directly.
			synctest.Test(t, func(t *testing.T) {
				service, err := New(t.Context(), Config{DSN: filepath.Join(t.TempDir(), "service.db"), Auth: AuthConfig{TrustCallerAuthentication: true}})
				require.NoError(t, err)
				defer func() { require.NoError(t, service.Close()) }()
				p, err := service.store.CreateProject(t.Context(), "example-"+provider)
				require.NoError(t, err)
				i, _, err := service.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Native issue", Author: "worker"})
				require.NoError(t, err)
				b, err := service.store.UpsertIssueSyncBinding(t.Context(), upstream.Binding(t, p.ID, provider))
				require.NoError(t, err)
				body, err := json.Marshal(map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issue-sync/%s/publish", p.ID, provider), bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				resp := httptest.NewRecorder()
				service.Handler().ServeHTTP(resp, req)
				var out map[string]any
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
				require.Equal(t, http.StatusOK, resp.Code, out)
				require.Equal(t, "created", out["result"])
				require.Equal(t, 1, upstream.Creates(provider))
				mapping, err := service.store.ImportMappingBySource(t.Context(), p.ID, b.SourceKey, "issue", out["external_id"].(string))
				require.NoError(t, err)
				require.Equal(t, &i.ID, mapping.IssueID)
			})
		})
	}
}
