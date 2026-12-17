package daemon_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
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
		resp, raw := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}})
		require.Equal(t, 200, resp.StatusCode, string(raw))
	})
	for _, provider := range []string{"twenty", "ticktick"} {
		t.Run(provider, func(t *testing.T) {
			d := openTestDB(t)
			p, err := d.db.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			other, err := d.db.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 300})
			require.NoError(t, err)
			config := daemon.ServerConfig{DB: d.db, TwentySyncFetcher: newLifecycleTwentyFetcher(), TickTickSyncFetcher: &lifecycleTickTick{data: tickticksync.ProjectData{Project: tickticksync.Project{ID: "project-1", Name: "Example tasks", Kind: "TASK"}}}}
			server := startTestServer(t, config)
			body := map[string]any{}
			if provider == "ticktick" {
				body["config"] = map[string]any{"project_id": "project-1"}
			}
			resp, raw := postJSON(t, server, issueSyncEndpoint(p.ID, provider, "enable"), body)
			require.Equal(t, 200, resp.StatusCode, string(raw))
			still, err := d.db.IssueSyncBindingByID(t.Context(), other.ID)
			require.NoError(t, err)
			require.True(t, still.Enabled)
		})
	}
}
