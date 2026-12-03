package federation_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
)

func TestRelayClaimHolderMappingSupportsLeafMutationAndPendingRetry(t *testing.T) {
	t.Run("online acquire then edit", func(t *testing.T) {
		_, _, leaf, issue := newRelayClaimChain(t)
		status, acquired := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, acquired.Granted)
		require.NotNil(t, acquired.Lease)
		leafBinding, err := leaf.store.FederationBindingByProject(t.Context(), leaf.project.ID)
		require.NoError(t, err)
		require.Equal(t, leaf.store.InstanceUID(), acquired.Lease.HolderInstanceUID)
		require.Equal(t, leafBinding.Actor, acquired.Lease.Holder)

		body, err := json.Marshal(map[string]string{"actor": leaf.account, "title": "edited through relay claim"})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPatch,
			fmt.Sprintf("%s/api/v1/projects/%d/issues/%s", leaf.http.URL, leaf.project.ID, issue.ShortID), bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+leaf.userToken)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		responseBody, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(responseBody))
		updated, err := leaf.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "edited through relay claim", updated.Title)
	})

	t.Run("offline acquire resolves through relay", func(t *testing.T) {
		_, relay, leaf, issue := newRelayClaimChain(t)
		binding, err := leaf.store.FederationBindingByProject(t.Context(), leaf.project.ID)
		require.NoError(t, err)
		const offlineURL = "http://127.0.0.1:1"
		binding, err = leaf.store.RebindFederationBinding(t.Context(), db.RebindFederationBindingParams{
			ProjectID: leaf.project.ID, ExpectedHubURL: binding.HubURL,
			HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
			TargetHubURL: offlineURL,
		})
		require.NoError(t, err)
		credential := leaf.credential
		credential.HubURL = offlineURL
		require.NoError(t, leaf.credentials.StoreFederationCredential(t.Context(), leaf.project.UID, credential))
		status, pendingResponse := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, pendingResponse.Pending)
		require.NotEmpty(t, pendingResponse.RequestUID)

		binding, err = leaf.store.RebindFederationBinding(t.Context(), db.RebindFederationBindingParams{
			ProjectID: leaf.project.ID, ExpectedHubURL: offlineURL,
			HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
			TargetHubURL: relay.http.URL,
		})
		require.NoError(t, err)
		credential.HubURL = relay.http.URL
		require.NoError(t, leaf.credentials.StoreFederationCredential(t.Context(), leaf.project.UID, credential))
		require.NoError(t, federation.RetryPendingClaimsOnce(
			t.Context(), leaf.store, binding, credential, clientpkg.Opts{},
		))
		pending, err := leaf.store.ListPendingClaimRequests(t.Context(), leaf.project.ID, 10)
		require.NoError(t, err)
		require.Empty(t, pending, "the relay must return the leaf holder tuple so the pending request resolves")
		claimStatus, err := leaf.store.ClaimStatus(t.Context(), leaf.project.ID, issue.UID, time.Now().UTC())
		require.NoError(t, err)
		require.True(t, claimStatus.Held)
		require.Equal(t, leaf.store.InstanceUID(), claimStatus.Holder.HolderInstanceUID)
		leafBinding, err := leaf.store.FederationBindingByProject(t.Context(), leaf.project.ID)
		require.NoError(t, err)
		require.Equal(t, leafBinding.Actor, claimStatus.Holder.Holder)
	})
}

func TestRelayPendingClaimRetriesDuringBacklog(t *testing.T) {
	ctx := t.Context()
	root, relay, leaf, issue := newRelayClaimChain(t)
	binding, err := leaf.store.FederationBindingByProject(ctx, leaf.project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	binding, err = leaf.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.project.ID, ExpectedHubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	credential := leaf.credential
	credential.HubURL = offlineURL
	require.NoError(t, leaf.credentials.StoreFederationCredential(ctx, leaf.project.UID, credential))
	statusCode, pending := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, statusCode)
	require.True(t, pending.Pending)
	_, err = leaf.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.project.ID, ExpectedHubURL: offlineURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: relay.http.URL})
	require.NoError(t, err)
	credential.HubURL = relay.http.URL
	require.NoError(t, leaf.credentials.StoreFederationCredential(ctx, leaf.project.UID, credential))
	for i := range 6 {
		_, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Author: root.account, Title: fmt.Sprintf("backlog %d", i)})
		require.NoError(t, err)
	}
	syncRelayMatrixNode(t, relay)
	t.Cleanup(federation.SetRelaySyncTurnBudgetForTest(1, 2))
	runner := &federation.Runner{DB: leaf.store, Credentials: leaf.credentials}
	require.NoError(t, leaf.store.MarkPendingClaimAttempt(ctx, pending.RequestUID, "waiting for hub: unavailable", time.Now().Add(-16*time.Minute)))
	require.NoError(t, runner.RunOnce(ctx))
	issues, err := leaf.store.ListIssues(ctx, db.ListIssuesParams{ProjectID: leaf.project.ID})
	require.NoError(t, err)
	require.Less(t, len(issues), 7, "deliveries remain after the retry turn")
	requests, err := leaf.store.ListPendingClaimRequests(ctx, leaf.project.ID, 0)
	require.NoError(t, err)
	require.Empty(t, requests, "a due claim resolves while deliveries remain")
	status, err := root.store.ClaimStatusReadOnly(ctx, root.project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held)
}

func TestRelayPendingClaimPreservesQueuedAge(t *testing.T) {
	ctx := t.Context()
	root, relay, leaf, issue := newRelayClaimChain(t)
	leafBinding, err := leaf.store.FederationBindingByProject(ctx, leaf.project.ID)
	require.NoError(t, err)
	relayBinding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	_, err = leaf.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.project.ID, ExpectedHubURL: leafBinding.HubURL, HubProjectID: leafBinding.HubProjectID, HubProjectUID: leafBinding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	leafCred := leaf.credential
	leafCred.HubURL = offlineURL
	require.NoError(t, leaf.credentials.StoreFederationCredential(ctx, leaf.project.UID, leafCred))
	_, pending := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.True(t, pending.Pending)
	queued := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	_, err = leaf.store.(*sqlitestore.Store).ExecContext(ctx, `UPDATE pending_claim_requests SET requested_at = ? WHERE request_uid = ?`, queued.Format("2006-01-02T15:04:05.000Z"), pending.RequestUID)
	require.NoError(t, err)
	leafBinding, err = leaf.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.project.ID, ExpectedHubURL: offlineURL, HubProjectID: leafBinding.HubProjectID, HubProjectUID: leafBinding.HubProjectUID, TargetHubURL: relay.http.URL})
	require.NoError(t, err)
	leafCred.HubURL = relay.http.URL
	require.NoError(t, leaf.credentials.StoreFederationCredential(ctx, leaf.project.UID, leafCred))
	relayBinding, err = relay.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.project.ID, ExpectedHubURL: relayBinding.HubURL, HubProjectID: relayBinding.HubProjectID, HubProjectUID: relayBinding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	relayCred := relay.credential
	relayCred.HubURL = offlineURL
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, relay.project.UID, relayCred))
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, leaf.store, leafBinding, leafCred, clientpkg.Opts{}))
	requests, err := relay.store.ListPendingClaimRequests(ctx, relay.project.ID, 0)
	require.NoError(t, err)
	leafRequests, err := leaf.store.ListPendingClaimRequests(ctx, leaf.project.ID, 0)
	require.NoError(t, err)
	require.Len(t, requests, 1, "leaf requests: %+v", leafRequests)
	require.False(t, requests[0].RequestedAt.After(queued.Add(-db.ClaimTransitAllowance)))
	_, err = relay.store.(*sqlitestore.Store).ExecContext(ctx, `UPDATE pending_claim_requests SET requested_at = ? WHERE request_uid = ?`, time.Now().UTC().Add(-6*time.Minute).Format("2006-01-02T15:04:05.000Z"), requests[0].RequestUID)
	require.NoError(t, err)
	relayBinding, err = relay.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.project.ID, ExpectedHubURL: offlineURL, HubProjectID: relayBinding.HubProjectID, HubProjectUID: relayBinding.HubProjectUID, TargetHubURL: root.http.URL})
	require.NoError(t, err)
	relayCred.HubURL = root.http.URL
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, relay.store, relayBinding, relayCred, clientpkg.Opts{}))
	status, err := root.store.ClaimStatusReadOnly(ctx, root.project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, status.Held)
}

func TestRelayRejectsClaimExpiredInTransit(t *testing.T) {
	ctx := t.Context()
	root, _, leaf, issue := newRelayClaimChain(t)
	raw, err := json.Marshal(api.ClaimActionBody{ClientKind: "cli", ClaimKind: "timed", TTLSeconds: 300, QueuedAgeSeconds: 299})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/acquire", leaf.http.URL, leaf.project.ID, issue.UID), bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+leaf.userToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	status, err := root.store.ClaimStatusReadOnly(ctx, root.project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, status.Held)
}

func TestHubQueuedHardClaimBoundary(t *testing.T) {
	for _, tc := range []struct {
		age    int64
		status int
	}{
		{86390, http.StatusOK},
		{86391, http.StatusConflict},
	} {
		t.Run(fmt.Sprint(tc.age), func(t *testing.T) {
			root, _, _, issue := newRelayClaimChain(t)
			raw, err := json.Marshal(api.ClaimActionBody{ClientKind: "cli", ClaimKind: "hard", QueuedAgeSeconds: tc.age})
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/acquire", root.http.URL, root.project.ID, issue.UID), bytes.NewReader(raw))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+root.userToken)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			require.Equal(t, tc.status, resp.StatusCode)
		})
	}
}

func TestQueuedAgeAccumulatesAcrossRelayForwards(t *testing.T) {
	ctx := t.Context()
	_, relay, leaf, issue := newRelayClaimChain(t)
	age := make(chan int64, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body api.ClaimActionBody
		require.NoError(t, json.UnmarshalRead(r.Body, &body))
		age <- body.QueuedAgeSeconds
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(hub.Close)
	binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
	require.NoError(t, err)
	_, err = relay.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.project.ID, ExpectedHubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: hub.URL})
	require.NoError(t, err)
	credential := relay.credential
	credential.HubURL = hub.URL
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, relay.project.UID, credential))
	raw, err := json.Marshal(api.ClaimActionBody{ClientKind: "cli", ClaimKind: "timed", TTLSeconds: 300, QueuedAgeSeconds: 100})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/acquire", leaf.http.URL, leaf.project.ID, issue.UID), bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+leaf.userToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	var received int64
	select {
	case received = <-age:
	default:
		t.Fatal("hub did not receive the request")
	}
	require.GreaterOrEqual(t, received, int64(120))
}

func TestRelayPendingClaimRetainsIncomingLeafHolder(t *testing.T) {
	root, relay, leaf, issue := newRelayClaimChain(t)
	ctx := t.Context()
	binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	binding, err = relay.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{
		ProjectID: relay.project.ID, ExpectedHubURL: binding.HubURL,
		HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
		TargetHubURL: offlineURL,
	})
	require.NoError(t, err)
	relay.credential.HubURL = offlineURL
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, relay.project.UID, relay.credential))

	status, response := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, response.Pending)
	pending, err := relay.store.ListPendingClaimRequests(ctx, relay.project.ID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, leaf.store.InstanceUID(), pending[0].HolderInstanceUID,
		"a relay must retain the incoming child holder while the upstream grant is pending")

	binding, err = relay.store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{
		ProjectID: relay.project.ID, ExpectedHubURL: offlineURL,
		HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
		TargetHubURL: root.http.URL,
	})
	require.NoError(t, err)
	relay.credential.HubURL = root.http.URL
	require.NoError(t, relay.credentials.StoreFederationCredential(ctx, relay.project.UID, relay.credential))
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, relay.store, binding, relay.credential, clientpkg.Opts{}))
	claimStatus, err := relay.store.ClaimStatusReadOnly(ctx, relay.project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, claimStatus.Held)
	require.Equal(t, leaf.store.InstanceUID(), claimStatus.Holder.HolderInstanceUID,
		"the asynchronously resolved grant is cached under the incoming leaf identity")
}

func newRelayClaimChain(t *testing.T) (*relayMatrixNode, *relayMatrixNode, *relayMatrixNode, db.Issue) {
	t.Helper()
	return newRelayClaimChainWithSetup(t, nil)
}

func newRelayClaimChainWithSetup(t *testing.T, setup func(*relayMatrixNode)) (*relayMatrixNode, *relayMatrixNode, *relayMatrixNode, db.Issue) {
	t.Helper()
	root := newRelayMatrixNode(t, "sqlite", "company-member")
	if setup != nil {
		setup(root)
	}
	project, err := root.store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root.project = project
	_, err = root.store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.store.PinRootAuthority(t.Context(), db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	issue, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{
		ProjectID: project.ID, Author: root.account, Title: "claim target",
	})
	require.NoError(t, err)

	relay := newRelayMatrixNode(t, "sqlite", "personal-member")
	leaf := newRelayMatrixNode(t, "sqlite", "leaf-member")
	if setup != nil {
		setup(relay)
		setup(leaf)
	}
	enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	syncRelayMatrixNode(t, relay)
	enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
	syncRelayMatrixNode(t, leaf)
	return root, relay, leaf, issue
}

// R4/A7: the root arbitrates; two leaves sharing an account and client label
// cannot renew or release each other's root lease through the personal relay.
func TestRelayRootClaimAuthority(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRelayMatrixNode(t, backend, "company-member")
			personal := newRelayMatrixNode(t, backend, "personal-member")
			first := newRelayMatrixNode(t, backend, "leaf-member")
			second := newRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.project = project
			_, err = root.store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			enrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			enrollRelayMatrixReplica(t, personal, first, "first-alias", false)
			enrollRelayMatrixReplica(t, personal, second, "second-alias", false)
			owner := daemon.NewServer(daemon.ServerConfig{DB: personal.store, FederationCredentials: personal.credentials, Auth: config.AuthConfig{Token: "lifecycle-owner-test-token"}})
			t.Cleanup(func() { require.NoError(t, owner.Close()) })
			ownerHTTP := httptest.NewServer(owner.Handler())
			t.Cleanup(ownerHTTP.Close)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/leave", ownerHTTP.URL, personal.project.ID), bytes.NewBufferString(`{"disposition":"archive","force":true,"actor":"local-owner"}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer lifecycle-owner-test-token")
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			_ = response.Body.Close()
			require.Equal(t, http.StatusConflict, response.StatusCode, "active descendants block archive before credential or projection changes")
			preserved, err := personal.store.ProjectByID(t.Context(), personal.project.ID)
			require.NoError(t, err)
			require.Nil(t, preserved.DeletedAt)
			issue, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Author: root.account, Title: "Root lease isolation"})
			require.NoError(t, err)
			for _, node := range []*relayMatrixNode{personal, first, second} {
				syncRelayMatrixNode(t, node)
			}
			status, granted := relayClaimAction(t, first, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, granted.Granted)
			require.NotNil(t, granted.Lease)
			require.Equal(t, personal.account, granted.Lease.Holder)
			rootState, err := root.store.ClaimStatusReadOnly(t.Context(), project.ID, issue.UID, time.Now().UTC())
			require.NoError(t, err)
			require.True(t, rootState.Held)
			require.Equal(t, granted.Lease.ClaimUID, rootState.Claim.ClaimUID)
			require.Equal(t, root.account, rootState.Claim.Holder)
			for _, action := range []string{"renew", "release"} {
				status, _ := relayClaimAction(t, second, issue.UID, action, "cli")
				require.Equal(t, http.StatusConflict, status, "second leaf cannot %s first leaf's root lease", action)
				status, _ = relayClaimAction(t, second, issue.UID, action, granted.Lease.ClientKind)
				require.Equal(t, http.StatusConflict, status, "copying the visible root client identity grants no leaf authority")
			}
			status, denied := relayClaimAction(t, second, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.False(t, denied.Granted)
			status, renewed := relayClaimAction(t, first, issue.UID, "renew", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, renewed.Granted)
			require.Equal(t, granted.Lease.ClaimUID, renewed.Lease.ClaimUID)
			status, released := relayClaimAction(t, first, issue.UID, "release", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, released.Granted)
			status, next := relayClaimAction(t, second, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, next.Granted)
			require.NotEqual(t, granted.Lease.ClientKind, next.Lease.ClientKind, "root holder tuple retains device isolation")
		})
	}
}

func relayClaimAction(t *testing.T, node *relayMatrixNode, issueUID, action, kind string) (int, api.ClaimActionResponseBody) {
	t.Helper()
	raw, err := json.Marshal(api.ClaimActionBody{Holder: "forged-holder-label", ClientKind: kind, ClaimKind: "timed", TTLSeconds: 300})
	require.NoError(t, err)
	path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/%s", node.http.URL, node.project.ID, issueUID, action)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+node.userToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	var output api.ClaimActionResponseBody
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(data, &output))
	}
	return resp.StatusCode, output
}
