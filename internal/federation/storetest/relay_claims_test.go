package storetest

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
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayClaimHolderMappingSupportsLeafMutationAndPendingRetry(t *testing.T) {
	t.Run("online acquire then edit", func(t *testing.T) {
		_, _, leaf, issue := federationtest.NewRelayClaimChain(t)
		status, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, acquired.Granted)
		require.NotNil(t, acquired.Lease)
		leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
		require.NoError(t, err)
		require.Equal(t, leaf.Store.InstanceUID(), acquired.Lease.HolderInstanceUID)
		require.Equal(t, leafBinding.Actor, acquired.Lease.Holder)

		body, err := json.Marshal(map[string]string{"actor": leaf.Account, "title": "edited through relay claim"})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPatch,
			fmt.Sprintf("%s/api/v1/projects/%d/issues/%s", leaf.HTTP.URL, leaf.Project.ID, issue.ShortID), bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+leaf.UserToken)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		responseBody, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(responseBody))
		updated, err := leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "edited through relay claim", updated.Title)
	})

	t.Run("offline acquire resolves through relay", func(t *testing.T) {
		_, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
		binding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
		require.NoError(t, err)
		const offlineURL = "http://127.0.0.1:1"
		binding, err = leaf.Store.RebindFederationBinding(t.Context(), db.RebindFederationBindingParams{
			ProjectID: leaf.Project.ID, ExpectedHubURL: binding.HubURL,
			HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
			TargetHubURL: offlineURL,
		})
		require.NoError(t, err)
		credential := leaf.Credential
		credential.HubURL = offlineURL
		require.NoError(t, leaf.Credentials.StoreFederationCredential(t.Context(), leaf.Project.UID, credential))
		status, pendingResponse := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, pendingResponse.Pending)
		require.NotEmpty(t, pendingResponse.RequestUID)

		binding, err = leaf.Store.RebindFederationBinding(t.Context(), db.RebindFederationBindingParams{
			ProjectID: leaf.Project.ID, ExpectedHubURL: offlineURL,
			HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
			TargetHubURL: relay.HTTP.URL,
		})
		require.NoError(t, err)
		credential.HubURL = relay.HTTP.URL
		require.NoError(t, leaf.Credentials.StoreFederationCredential(t.Context(), leaf.Project.UID, credential))
		require.NoError(t, federation.RetryPendingClaimsOnce(
			t.Context(), leaf.Store, binding, credential, clientpkg.Opts{},
		))
		pending, err := leaf.Store.ListPendingClaimRequests(t.Context(), leaf.Project.ID, 10)
		require.NoError(t, err)
		require.Empty(t, pending, "the relay must return the leaf holder tuple so the pending request resolves")
		claimStatus, err := leaf.Store.ClaimStatus(t.Context(), leaf.Project.ID, issue.UID, time.Now().UTC())
		require.NoError(t, err)
		require.True(t, claimStatus.Held)
		require.Equal(t, leaf.Store.InstanceUID(), claimStatus.Holder.HolderInstanceUID)
		leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
		require.NoError(t, err)
		require.Equal(t, leafBinding.Actor, claimStatus.Holder.Holder)
	})
}

func TestRelayPendingClaimPreservesQueuedAge(t *testing.T) {
	ctx := t.Context()
	root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	leafBinding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
	require.NoError(t, err)
	relayBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	_, err = leaf.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.Project.ID, ExpectedHubURL: leafBinding.HubURL, HubProjectID: leafBinding.HubProjectID, HubProjectUID: leafBinding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	leafCred := leaf.Credential
	leafCred.HubURL = offlineURL
	require.NoError(t, leaf.Credentials.StoreFederationCredential(ctx, leaf.Project.UID, leafCred))
	_, pending := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.True(t, pending.Pending)
	queued := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	_, err = leaf.Store.(*sqlitestore.Store).ExecContext(ctx, `UPDATE pending_claim_requests SET requested_at = ? WHERE request_uid = ?`, queued.Format("2006-01-02T15:04:05.000Z"), pending.RequestUID)
	require.NoError(t, err)
	leafBinding, err = leaf.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: leaf.Project.ID, ExpectedHubURL: offlineURL, HubProjectID: leafBinding.HubProjectID, HubProjectUID: leafBinding.HubProjectUID, TargetHubURL: relay.HTTP.URL})
	require.NoError(t, err)
	leafCred.HubURL = relay.HTTP.URL
	require.NoError(t, leaf.Credentials.StoreFederationCredential(ctx, leaf.Project.UID, leafCred))
	relayBinding, err = relay.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.Project.ID, ExpectedHubURL: relayBinding.HubURL, HubProjectID: relayBinding.HubProjectID, HubProjectUID: relayBinding.HubProjectUID, TargetHubURL: offlineURL})
	require.NoError(t, err)
	relayCred := relay.Credential
	relayCred.HubURL = offlineURL
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relayCred))
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, leaf.Store, leafBinding, leafCred, clientpkg.Opts{}))
	requests, err := relay.Store.ListPendingClaimRequests(ctx, relay.Project.ID, 0)
	require.NoError(t, err)
	leafRequests, err := leaf.Store.ListPendingClaimRequests(ctx, leaf.Project.ID, 0)
	require.NoError(t, err)
	require.Len(t, requests, 1, "leaf requests: %+v", leafRequests)
	require.WithinDuration(t, queued, requests[0].RequestedAt, 5*time.Second)
	_, err = relay.Store.(*sqlitestore.Store).ExecContext(ctx, `UPDATE pending_claim_requests SET requested_at = ? WHERE request_uid = ?`, time.Now().UTC().Add(-6*time.Minute).Format("2006-01-02T15:04:05.000Z"), requests[0].RequestUID)
	require.NoError(t, err)
	relayBinding, err = relay.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.Project.ID, ExpectedHubURL: offlineURL, HubProjectID: relayBinding.HubProjectID, HubProjectUID: relayBinding.HubProjectUID, TargetHubURL: root.HTTP.URL})
	require.NoError(t, err)
	relayCred.HubURL = root.HTTP.URL
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, relay.Store, relayBinding, relayCred, clientpkg.Opts{}))
	status, err := root.Store.ClaimStatusReadOnly(ctx, root.Project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, status.Held)
}

func TestQueuedAgeAccumulatesAcrossRelayForwards(t *testing.T) {
	ctx := t.Context()
	_, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	age := make(chan int64, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body api.ClaimActionBody
		require.NoError(t, json.UnmarshalRead(r.Body, &body))
		age <- body.QueuedAgeSeconds
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(hub.Close)
	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	_, err = relay.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: relay.Project.ID, ExpectedHubURL: binding.HubURL, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: hub.URL})
	require.NoError(t, err)
	credential := relay.Credential
	credential.HubURL = hub.URL
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, credential))
	raw, err := json.Marshal(api.ClaimActionBody{ClientKind: "cli", ClaimKind: "timed", TTLSeconds: 300, QueuedAgeSeconds: 100})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/acquire", leaf.HTTP.URL, leaf.Project.ID, issue.UID), bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+leaf.UserToken)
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
	require.GreaterOrEqual(t, received, int64(100))
}

func TestRelayPendingClaimRetainsIncomingLeafHolder(t *testing.T) {
	root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	ctx := t.Context()
	binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
	require.NoError(t, err)
	const offlineURL = "http://127.0.0.1:1"
	binding, err = relay.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{
		ProjectID: relay.Project.ID, ExpectedHubURL: binding.HubURL,
		HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
		TargetHubURL: offlineURL,
	})
	require.NoError(t, err)
	relay.Credential.HubURL = offlineURL
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relay.Credential))

	status, response := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, response.Pending)
	pending, err := relay.Store.ListPendingClaimRequests(ctx, relay.Project.ID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, leaf.Store.InstanceUID(), pending[0].HolderInstanceUID,
		"a relay must retain the incoming child holder while the upstream grant is pending")

	binding, err = relay.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{
		ProjectID: relay.Project.ID, ExpectedHubURL: offlineURL,
		HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID,
		TargetHubURL: root.HTTP.URL,
	})
	require.NoError(t, err)
	relay.Credential.HubURL = root.HTTP.URL
	require.NoError(t, relay.Credentials.StoreFederationCredential(ctx, relay.Project.UID, relay.Credential))
	require.NoError(t, federation.RetryPendingClaimsOnce(ctx, relay.Store, binding, relay.Credential, clientpkg.Opts{}))
	claimStatus, err := relay.Store.ClaimStatusReadOnly(ctx, relay.Project.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, claimStatus.Held)
	require.Equal(t, leaf.Store.InstanceUID(), claimStatus.Holder.HolderInstanceUID,
		"the asynchronously resolved grant is cached under the incoming leaf identity")
}

// R4/A7: the root arbitrates; two leaves sharing an account and client label
// cannot renew or release each other's root lease through the personal relay.
func TestRelayRootClaimAuthority(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			first := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			second := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.EnrollRelayMatrixReplica(t, personal, first, "first-alias", false)
			federationtest.EnrollRelayMatrixReplica(t, personal, second, "second-alias", false)
			owner := daemon.NewServer(httpd.Config{DB: personal.Store, FederationCredentials: personal.Credentials, Auth: config.AuthConfig{Token: "lifecycle-owner-test-token"}})
			t.Cleanup(func() { require.NoError(t, owner.Close()) })
			ownerHTTP := httptest.NewServer(owner.Handler())
			t.Cleanup(ownerHTTP.Close)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/leave", ownerHTTP.URL, personal.Project.ID), bytes.NewBufferString(`{"disposition":"archive","force":true,"actor":"local-owner"}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer lifecycle-owner-test-token")
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			_ = response.Body.Close()
			require.Equal(t, http.StatusConflict, response.StatusCode, "active descendants block archive before credential or projection changes")
			preserved, err := personal.Store.ProjectByID(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.Nil(t, preserved.DeletedAt)
			issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: root.Account, Title: "Root lease isolation"})
			require.NoError(t, err)
			for _, node := range []*federationtest.RelayMatrixNode{personal, first, second} {
				federationtest.SyncRelayMatrixNode(t, node)
			}
			status, granted := federationtest.RelayClaimAction(t, first, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, granted.Granted)
			require.NotNil(t, granted.Lease)
			require.Equal(t, personal.Account, granted.Lease.Holder)
			rootState, err := root.Store.ClaimStatusReadOnly(t.Context(), project.ID, issue.UID, time.Now().UTC())
			require.NoError(t, err)
			require.True(t, rootState.Held)
			require.Equal(t, granted.Lease.ClaimUID, rootState.Claim.ClaimUID)
			require.Equal(t, root.Account, rootState.Claim.Holder)
			for _, action := range []string{"renew", "release"} {
				status, _ := federationtest.RelayClaimAction(t, second, issue.UID, action, "cli")
				require.Equal(t, http.StatusConflict, status, "second leaf cannot %s first leaf's root lease", action)
				status, _ = federationtest.RelayClaimAction(t, second, issue.UID, action, granted.Lease.ClientKind)
				require.Equal(t, http.StatusConflict, status, "copying the visible root client identity grants no leaf authority")
			}
			status, denied := federationtest.RelayClaimAction(t, second, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.False(t, denied.Granted)
			status, renewed := federationtest.RelayClaimAction(t, first, issue.UID, "renew", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, renewed.Granted)
			require.Equal(t, granted.Lease.ClaimUID, renewed.Lease.ClaimUID)
			status, released := federationtest.RelayClaimAction(t, first, issue.UID, "release", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, released.Granted)
			status, next := federationtest.RelayClaimAction(t, second, issue.UID, "acquire", "cli")
			require.Equal(t, http.StatusOK, status)
			require.True(t, next.Granted)
			require.NotEqual(t, granted.Lease.ClientKind, next.Lease.ClientKind, "root holder tuple retains device isolation")
		})
	}
}
