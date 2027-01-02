package federationapi_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

// A purge of another task makes the hub write its state again. Edits made
// while the bridge was disconnected are newer than that state and survive the
// reconnect on both sides.
func TestFederationBridgeReconnectKeepsOfflineEditsAfterPurge(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	store := daemontest.OpenReplicaServiceStore(t)
	local := newBridgeLocalDaemon(t, store, hub.catalog(hub.root.Server.URL))
	connect := func() db.Project {
		t.Helper()
		code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, false), bridgeOwnerHeaders)
		require.Equal(t, http.StatusOK, code, string(raw))
		shared, err := store.ProjectByUID(ctx, hub.root.Private.UID)
		require.NoError(t, err)
		credential, found, err := config.DefaultFederationCredentialStore().FederationCredential(ctx, shared.UID)
		require.NoError(t, err)
		require.True(t, found)
		for range 2 {
			binding, err := store.FederationBindingByProject(ctx, shared.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, store, binding, credential))
		}
		return shared
	}
	purged, _, err := hub.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.root.Private.ID, Title: "Purged", Author: "member"})
	require.NoError(t, err)
	connect()
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges/shared-replica/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))

	issue, err := store.IssueByUID(ctx, hub.root.Issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	body := "written while disconnected"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "local-member"})
	require.NoError(t, err)
	_, err = hub.store.PurgeIssue(ctx, purged.ID, "admin", nil)
	require.NoError(t, err)

	connect()
	for name, side := range map[string]db.Storage{"hub": hub.store, "spoke": store} {
		got, err := side.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err, name)
		require.Equal(t, body, got.Body, name)
	}
}
