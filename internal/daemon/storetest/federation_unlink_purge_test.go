package storetest

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

// A purge elsewhere that only removes a link must not refresh this hub's
// baseline: new snapshots override edits a spoke made while it was offline.
func TestUnlinkPurgeKeepsFederationBaseline(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		ctx := t.Context()
		linked, err := store.CreateProject(ctx, "linked-project")
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: linked.ID, Title: "Blocker", Author: "admin",
			Links: []db.InitialLink{{Type: "blocks", ToNumber: f.Issue.ID}},
		})
		require.NoError(t, err)
		enabled, err := store.EnableProjectFederation(ctx, f.Private.ID, "admin")
		require.NoError(t, err)
		_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: linked.ID, Actor: "admin", Force: true})
		require.NoError(t, err)
		purged, err := store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: linked.ID, Actor: "admin"})
		require.NoError(t, err)
		require.Contains(t, purged.ResetProjectIDs, f.Private.ID, "local clients still reload")

		path := fmt.Sprintf("/api/v1/projects/%d/federation", f.Private.ID)
		request := func(method, path string, body any) api.ProjectFederationBody {
			t.Helper()
			status, _, raw := f.Request(t, method, path, "member", body, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var got api.ProjectFederationBody
			require.NoError(t, json.Unmarshal(raw, &got))
			return got
		}
		before, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, enabled.ReplayHorizonEventID, request(http.MethodGet, path, nil).ReplayHorizonEventID)
		require.Equal(t, enabled.ReplayHorizonEventID,
			request(http.MethodPost, path+"/enable", map[string]any{"actor": "member"}).ReplayHorizonEventID)
		after, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, before, after, "no new snapshots")

		lost, err := store.PurgeIssue(ctx, f.Issue.ID, "admin", nil)
		require.NoError(t, err)
		refreshed := request(http.MethodGet, path, nil).ReplayHorizonEventID
		require.Greater(t, refreshed, *lost.PurgeResetAfterEventID, "lost history needs a new baseline")
		require.Equal(t, refreshed, request(http.MethodGet, path, nil).ReplayHorizonEventID, "one refresh is enough")
	})
}
