package syncapi_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/tickticksync"
)

func TestIssueSyncEnableCoexistsWithOtherProvider(t *testing.T) {
	t.Run("github", func(t *testing.T) {
		h := newGitHubSyncHandlerHarness(t)
		_, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 300})
		require.NoError(t, err)
		h.fetcher.repo = githubsync.Repository{NodeID: "R_exampleNode", ID: 12345, FullName: "example-owner/example-repo"}
		resp, raw := daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}})
		require.Equal(t, 200, resp.StatusCode, string(raw))
		h.fetcher.repo = githubsync.Repository{NodeID: "R_secondNode", ID: 67890, FullName: "example-owner/second-repo"}
		resp, raw = daemontest.PostJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "second-repo"}})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_sync_project_bound")
	})
	for _, provider := range []string{"twenty", "ticktick"} {
		t.Run(provider, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			p, err := d.Db.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			other, err := d.Db.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 300})
			require.NoError(t, err)
			config := httpd.Config{DB: d.Db, TwentySyncFetcher: newLifecycleTwentyFetcher(), TickTickSyncFetcher: &lifecycleTickTick{data: tickticksync.ProjectData{Project: tickticksync.Project{ID: "project-1", Name: "Example tasks", Kind: "TASK"}}}}
			server := daemontest.StartTestServer(t, config)
			body := map[string]any{}
			if provider == "ticktick" {
				body["config"] = map[string]any{"project_id": "project-1"}
			}
			resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, provider, "enable"), body)
			require.Equal(t, 200, resp.StatusCode, string(raw))
			still, err := d.Db.IssueSyncBindingByID(t.Context(), other.ID)
			require.NoError(t, err)
			require.True(t, still.Enabled)
		})
	}
}
