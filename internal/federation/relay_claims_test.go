package federation_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayPendingClaimRetriesDuringBacklog(t *testing.T) {
	ctx := t.Context()
	root, relay, leaf, issue := newRelayClaimChain(t)
	binding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	binding, err = leaf.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.Project.ID, ExpectedHubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	credential := leaf.Credential
	credential.HubURL = offlineURL
	require.NoError(t, leaf.Credentials.StoreFederationCredential(ctx, leaf.Project.UID, credential))
	statusCode, pending := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, statusCode)
	require.True(t, pending.Pending)
	_, err = leaf.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.Project.ID, ExpectedHubURL: offlineURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: relay.HTTP.URL})
	require.NoError(t, err)
	credential.HubURL = relay.HTTP.URL
	require.NoError(t, leaf.Credentials.StoreFederationCredential(ctx, leaf.Project.UID, credential))
	for i := range 6 {
		_, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: root.Account, Title: fmt.Sprintf("backlog %d", i)})
		require.NoError(t, err)
	}
	syncRelayMatrixNode(t, relay)
	t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
	runner := &federation.Runner{DB: leaf.Store, Credentials: leaf.Credentials}
	require.NoError(t, leaf.Store.MarkPendingClaimAttempt(ctx, pending.RequestUID, "waiting for hub: unavailable", time.Now().Add(-16*time.Minute)))
	require.NoError(t, runner.RunOnce(ctx))
	issues, err := leaf.Store.ListIssues(ctx, db.ListIssuesParams{ProjectID: leaf.Project.ID})
	require.NoError(t, err)
	require.Less(t, len(issues), 7, "deliveries remain after the retry turn")
	requests, err := leaf.Store.ListPendingClaimRequests(ctx, leaf.Project.ID, 0)
	require.NoError(t, err)
	require.Empty(t, requests, "a due claim resolves while deliveries remain")
	status, err := root.Store.ClaimStatusReadOnly(ctx, root.Project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held)
}

func TestClaimNextReadyRelayPushBoundary(t *testing.T) {
	root := federationtest.NewRecoveryRoot(t, "sqlite")
	node := federationtest.NewRelayMatrixNode(t, "sqlite", "local-member")
	federationtest.EnrollRelayMatrixReplica(t, root, node, "relay-project", false)
	ctx := t.Context()
	_, first, err := node.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: node.Project.ID, Title: "Existing work", Author: node.Account})
	require.NoError(t, err)
	_, _, err = node.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: node.Project.ID, Title: "Later work", Author: node.Account})
	require.NoError(t, err)
	binding, err := node.Store.FederationBindingByProject(ctx, node.Project.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(feddb.WithFederationPushThrough(ctx, first.ID), node.Store, binding, node.Credential))
	events, err := root.Store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: root.Project.ID, Types: []string{"issue.created"}, Limit: 2})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, first.UID, events[0].UID)
}
