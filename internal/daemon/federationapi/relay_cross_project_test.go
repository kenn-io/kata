package federationapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestFederationBridgeCrossProjectLinks(t *testing.T) {
	for _, phase := range []string{"metadata", "enrollment"} {
		t.Run(phase, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			hub := newBridgeHubFixture(t)
			other, err := hub.store.CreateProject(t.Context(), "other-project")
			require.NoError(t, err)
			issue, _, err := hub.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "Other issue", Author: "admin"})
			require.NoError(t, err)
			hubURL := hub.root.Server.URL
			preflights := []bool{true, false}
			var linked atomic.Bool
			if phase == "metadata" {
				_, err = hub.store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: hub.root.Issue.ID, ToIssueID: issue.ID, Type: "blocks", Author: "admin"})
				require.NoError(t, err)
			} else {
				// A link appearing after metadata must still prevent enrollment.
				delayed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && r.URL.Path == "/api/v1/federation/enrollments" {
						_, linkErr := hub.store.CreateLink(r.Context(), db.CreateLinkParams{FromIssueID: hub.root.Issue.ID, ToIssueID: issue.ID, Type: "related", Author: "admin"})
						if linkErr != nil {
							t.Error(linkErr)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						linked.Store(true)
					}
					hub.root.Server.Config.Handler.ServeHTTP(w, r)
				}))
				t.Cleanup(delayed.Close)
				hubURL = delayed.URL
				preflights = []bool{false}
			}
			local := newBridgeLocalDaemon(t, daemontest.OpenReplicaServiceStore(t), hub.catalog(hubURL))
			for _, preflight := range preflights {
				code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, preflight), bridgeOwnerHeaders)
				require.Equal(t, http.StatusConflict, code, "preflight=%v: %s", preflight, raw)
				require.Equal(t, "relay_cross_project_links", daemontest.BridgeErrorCode(t, raw))
			}
			if phase == "enrollment" {
				require.True(t, linked.Load())
			}
			grants, err := hub.store.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			require.Empty(t, grants)
			if phase == "metadata" {
				_, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), hub.root.Private.UID)
				require.NoError(t, err)
				require.False(t, found)
			}
		})
	}
}

func TestFederationBridgePreflightReportsUncheckedOldHub(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Older hubs ignore the relay metadata query parameter.
		r.URL.RawQuery = ""
		hub.root.Server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(oldHub.Close)
	local := newBridgeLocalDaemon(t, daemontest.OpenReplicaServiceStore(t), hub.catalog(oldHub.URL))
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, true), bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))
	var preview map[string]any
	require.NoError(t, json.Unmarshal(raw, &preview))
	require.Equal(t, "ready", preview["status"])
	require.Equal(t, false, preview["hub_links_checked"], "an older hub cannot confirm the link check")

	code, _, raw = local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, false), bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))
	require.Contains(t, string(raw), `"status":"connected"`)
}

func TestFederationBridgePreflightReportsCheckedHub(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	local := newBridgeLocalDaemon(t, daemontest.OpenReplicaServiceStore(t), hub.catalog(hub.root.Server.URL))
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, true), bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))
	var preview map[string]any
	require.NoError(t, json.Unmarshal(raw, &preview))
	require.Equal(t, "ready", preview["status"])
	require.Equal(t, true, preview["hub_links_checked"])
}

func TestFederationBridgeLocalCrossProjectLinks(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(t.Context(), "shared-replica", hub.root.Private.UID)
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Local issue", Author: "admin"})
	require.NoError(t, err)
	other, err := store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	otherIssue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "Other issue", Author: "admin"})
	require.NoError(t, err)
	_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: otherIssue.ID, Type: "blocks", Author: "admin"})
	require.NoError(t, err)
	local := newBridgeLocalDaemon(t, store, hub.catalog(hub.root.Server.URL))
	for _, preflight := range []bool{true, false} {
		t.Run(fmt.Sprintf("preflight=%v", preflight), func(t *testing.T) {
			code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, preflight), bridgeOwnerHeaders)
			require.Equal(t, http.StatusConflict, code, string(raw))
			require.Equal(t, "relay_cross_project_links", daemontest.BridgeErrorCode(t, raw))
			require.Contains(t, string(raw), "locally")
		})
	}
	grants, err := hub.store.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	require.Empty(t, grants)
	_, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), project.UID)
	require.NoError(t, err)
	require.False(t, found)
}

func TestFederationBridgeLocalProjectGoneDuringLinkCheck(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	store := daemontest.OpenReplicaServiceStore(t)
	_, err := store.CreateProjectWithUID(t.Context(), "shared-replica", hub.root.Private.UID)
	require.NoError(t, err)
	local := newBridgeLocalDaemon(t, daemontest.RelayLinkCheckStore{Storage: store, Err: db.ErrNotFound}, hub.catalog(hub.root.Server.URL))
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, true), bridgeOwnerHeaders)
	require.Equal(t, http.StatusNotFound, code, string(raw))
	require.Equal(t, "project_not_found", daemontest.BridgeErrorCode(t, raw), "a local race must not look like a local authorization failure")
}

func TestFederationBridgePreflightAllowsSameHubDirectSpokePeerLink(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	ctx := t.Context()
	hubPeer, err := hub.store.CreateProject(ctx, "peer-shared")
	require.NoError(t, err)
	_, err = hub.store.EnableProjectFederation(ctx, hubPeer.ID, "admin")
	require.NoError(t, err)
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "shared-replica", hub.root.Private.UID)
	require.NoError(t, err)
	peer, err := store.CreateProjectWithUID(ctx, "peer-replica", hubPeer.UID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: hub.root.Server.URL, HubProjectID: hub.root.Private.ID, HubProjectUID: project.UID,
		Actor: "member", PushEnabled: true, Enabled: true,
	})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: peer.ID, Role: db.FederationRoleSpoke,
		HubURL: hub.root.Server.URL, HubProjectID: hubPeer.ID, HubProjectUID: peer.UID,
		Actor: "member", PushEnabled: true, Enabled: true,
	})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Local issue", Author: "member"})
	require.NoError(t, err)
	peerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: peer.ID, Title: "Peer issue", Author: "member"})
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peerIssue.ID, Type: "related", Author: "member"})
	require.NoError(t, err)
	local := newBridgeLocalDaemon(t, store, hub.catalog(hub.root.Server.URL))
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, true), bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, "preflight must allow a direct spoke linked to a sibling direct spoke on the same root hub: %s", raw)
}
