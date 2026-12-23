package replica_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationcoord"
)

const (
	rebindSourceURL = "http://192.0.2.10:7777"
	rebindTargetURL = "https://hub.example/kata"
)

type rebindFailingStore struct {
	db.Storage
	err error
}

type rebindBlockingClaimCommitStore struct {
	db.Storage
	commitStarted chan struct{}
	commitRelease chan struct{}
}

type rebindLeaveValidationBarrierStore struct {
	db.Storage
	validated chan struct{}
	resume    chan struct{}
}

type rebindFailingLeaveFenceStore struct {
	db.Storage
	fenceEntered chan struct{}
	fenceRelease chan struct{}
}

func (s *rebindFailingLeaveFenceStore) FenceFederationLeave(
	ctx context.Context,
	_ int64,
) error {
	close(s.fenceEntered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.fenceRelease:
		return errors.New("injected native leave fence failure")
	}
}

func (s *rebindLeaveValidationBarrierStore) ValidateFederationLeave(
	ctx context.Context,
	projectID int64,
) error {
	validator := s.Storage.(db.RelayLifecycleStore)
	if err := validator.ValidateFederationLeave(ctx, projectID); err != nil {
		return err
	}
	close(s.validated)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.resume:
		return nil
	}
}

func (s *rebindLeaveValidationBarrierStore) ValidateRelayLifecycle(ctx context.Context, projectID int64) error {
	return s.Storage.(db.RelayLifecycleStore).ValidateRelayLifecycle(ctx, projectID)
}

func (s *rebindLeaveValidationBarrierStore) FenceFederationLeave(ctx context.Context, projectID int64) error {
	return s.Storage.(db.RelayDisconnectFenceStore).FenceFederationLeave(ctx, projectID)
}

func (s *rebindLeaveValidationBarrierStore) FenceRelayDisconnect(ctx context.Context, projectID int64) error {
	return s.Storage.(db.RelayDisconnectFenceStore).FenceRelayDisconnect(ctx, projectID)
}

func (s *rebindFailingLeaveFenceStore) FenceRelayDisconnect(ctx context.Context, projectID int64) error {
	return s.Storage.(db.RelayDisconnectFenceStore).FenceRelayDisconnect(ctx, projectID)
}

func (s rebindBlockingClaimCommitStore) ApplyClaimStatus(
	ctx context.Context,
	projectID int64,
	issueUID string,
	status db.ClaimStatus,
) error {
	close(s.commitStarted)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.commitRelease:
	}
	return s.Storage.ApplyClaimStatus(ctx, projectID, issueUID, status)
}

func (s rebindFailingStore) RebindFederationBinding(context.Context, db.RebindFederationBindingParams) (db.FederationBinding, error) {
	return db.FederationBinding{}, s.err
}

func TestRebindFederationReplicaRejectsTargetBeforeCredentialRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog config.CatalogDaemonConfig
	}{
		{name: "missing name", catalog: config.CatalogDaemonConfig{URL: rebindTargetURL}},
		{name: "local entry", catalog: config.CatalogDaemonConfig{Name: "primary-hub", Local: true}},
		{name: "plaintext", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindSourceURL}},
		{name: "user info", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: "https://user@hub.example"}},
		{name: "query", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: "https://hub.example?x=1"}},
		{name: "empty query", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: "https://hub.example?"}},
		{name: "fragment", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: "https://hub.example#section"}},
		{name: "empty fragment", catalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: "https://hub.example#"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, project, _ := prepareFederationRebind(t, rebindSourceURL)
			credentials := daemontest.NewReplicaCredentialStore()
			fetchCalls := 0

			_, err := replica.RebindFederationReplica(
				t.Context(), store, credentials,
				replica.RebindFederationReplicaParams{
					ProjectID: project.ID, HubCatalog: tc.catalog,
					FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
						fetchCalls++
						return api.ProjectFederationBody{}, nil
					},
				},
			)

			require.ErrorIs(t, err, replica.ErrFederationReplicaInvalidInput)
			assert.Zero(t, credentials.ReadCalls)
			assert.Zero(t, fetchCalls)
		})
	}
}

func TestRebindFederationReplicaWaitsForOldEndpointSync(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestStarted)
		<-releaseRequest
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":11}`))
	}))
	t.Cleanup(oldHub.Close)

	store, project, binding := prepareFederationRebind(t, oldHub.URL)
	credentials := daemontest.NewReplicaCredentialStore()
	credential := daemontest.RebindCredential(oldHub.URL, false, false)
	credentials.Put(project.UID, credential)
	syncDone := make(chan error, 1)
	go func() {
		syncDone <- federation.SyncFederationOnce(t.Context(), store, binding, credential)
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		t.Fatal("old endpoint sync did not reach the hub")
	}

	rebindDone := make(chan error, 1)
	go func() {
		_, err := replica.RebindFederationReplica(
			t.Context(), store, credentials,
			replica.RebindFederationReplicaParams{
				ProjectID:  project.ID,
				HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
				FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
					return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
				},
			},
		)
		rebindDone <- err
	}()

	select {
	case err := <-rebindDone:
		t.Fatalf("rebind completed before the old endpoint sync drained: %v", err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the held old endpoint sync keeps the rebind in its drain wait
	}
	currentBinding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, oldHub.URL, currentBinding.HubURL)

	close(releaseRequest)
	require.NoError(t, <-syncDone)
	require.NoError(t, <-rebindDone)
	currentBinding, err = store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, rebindTargetURL, currentBinding.HubURL)
}

func TestRebindFederationReplicaWaitsForImmediateClaimForwardCommit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		suffix string
		body   []byte
	}{
		{name: "acquire", method: http.MethodPost, suffix: "lease/actions/acquire", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","claim_kind":"hard"}`)},
		{name: "renew", method: http.MethodPost, suffix: "lease/actions/renew", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","ttl_seconds":300}`)},
		{name: "release", method: http.MethodPost, suffix: "lease/actions/release", body: []byte(`{"holder":"spoke-cli","client_kind":"cli","reason":"done"}`)},
		{name: "status", method: http.MethodGet, suffix: "lease"},
		{name: "show refresh", method: http.MethodGet},
		{name: "claim gate refresh", method: http.MethodPatch, body: []byte(`{"actor":"sync-agent","title":"updated title"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			commitStarted := make(chan struct{})
			commitRelease := make(chan struct{})
			var releaseOnce sync.Once
			releaseCommit := func() { releaseOnce.Do(func() { close(commitRelease) }) }
			t.Cleanup(releaseCommit)

			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "claim target",
				Author:    "tester",
			})
			require.NoError(t, err)

			now := time.Now().UTC()
			claim := &api.IssueClaimOut{
				ClaimUID:          daemontest.ReplicaLocalProjectUID,
				ProjectID:         42,
				IssueUID:          issue.UID,
				Holder:            "sync-agent",
				HolderInstanceUID: store.InstanceUID(),
				ClientKind:        "cli",
				ClaimKind:         "hard",
				AcquiredAt:        now,
				Revision:          1,
				UpdatedAt:         now,
			}
			oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
						Held: true,
						Holder: api.ClaimPrincipalOut{
							HolderInstanceUID: store.InstanceUID(), Holder: "sync-agent", ClientKind: "cli",
						},
						Claim: claim, HubNow: now,
					}))
					return
				}
				require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{
					Granted: true,
					Holder: api.ClaimPrincipalOut{
						HolderInstanceUID: store.InstanceUID(), Holder: "sync-agent", ClientKind: "cli",
					},
					Claim: claim,
				}))
			}))
			t.Cleanup(oldHub.Close)

			binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke,
				HubURL: oldHub.URL, HubProjectID: 42, HubProjectUID: project.UID,
				ReplayHorizonEventID: 1, PushEnabled: true, Actor: "sync-agent",
				AllowInsecure: true, Enabled: true,
			})
			require.NoError(t, err)
			credentials := daemontest.NewReplicaCredentialStore()
			credential := daemontest.RebindCredential(oldHub.URL, false, false)
			credential.Capabilities = "claim"
			credentials.Put(project.UID, credential)

			blockingStore := rebindBlockingClaimCommitStore{
				Storage: store, commitStarted: commitStarted, commitRelease: commitRelease,
			}
			server := daemontest.StartTestServer(t, httpd.Config{
				DB: blockingStore, StartedAt: now, FederationCredentials: credentials,
				FederationCatalog: []config.CatalogDaemonConfig{{
					Name: "primary-hub", URL: rebindTargetURL,
				}},
				FederationRebindFetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
					return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
				},
			})
			claimPath := daemontest.IssuePathRef(project.ID, issue.ShortID, tc.suffix)
			claimDone := make(chan error, 1)
			go func() {
				req, requestErr := http.NewRequestWithContext(
					ctx, tc.method, server.URL+claimPath, bytes.NewReader(tc.body),
				)
				if requestErr != nil {
					claimDone <- requestErr
					return
				}
				if len(tc.body) > 0 {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, requestErr := http.DefaultClient.Do(req)
				if requestErr != nil {
					claimDone <- requestErr
					return
				}
				_, copyErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if copyErr != nil {
					claimDone <- copyErr
					return
				}
				if closeErr != nil {
					claimDone <- closeErr
					return
				}
				if resp.StatusCode != http.StatusOK {
					claimDone <- fmt.Errorf("claim request returned HTTP %d", resp.StatusCode)
					return
				}
				claimDone <- nil
			}()

			select {
			case <-commitStarted:
			case <-time.After(time.Second):
				t.Fatal("forwarded claim response did not reach its local commit")
			}

			rebindDone := make(chan error, 1)
			go func() {
				req, requestErr := http.NewRequestWithContext(
					ctx,
					http.MethodPost,
					fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/rebind", server.URL, project.ID),
					bytes.NewBufferString(`{"hub_catalog":"primary-hub"}`),
				)
				if requestErr != nil {
					rebindDone <- requestErr
					return
				}
				req.Header.Set("Content-Type", "application/json")
				resp, requestErr := http.DefaultClient.Do(req)
				if requestErr != nil {
					rebindDone <- requestErr
					return
				}
				_, copyErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if copyErr != nil {
					rebindDone <- copyErr
					return
				}
				if closeErr != nil {
					rebindDone <- closeErr
					return
				}
				if resp.StatusCode != http.StatusOK {
					rebindDone <- fmt.Errorf("rebind request returned HTTP %d", resp.StatusCode)
					return
				}
				rebindDone <- nil
			}()

			select {
			case rebindErr := <-rebindDone:
				releaseCommit()
				t.Fatalf("rebind completed before the forwarded claim committed: %v", rebindErr)
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; releaseCommit holds the forwarded claim, so the rebind must not complete
			}

			releaseCommit()
			require.NoError(t, <-claimDone)
			require.NoError(t, <-rebindDone)
			converged, err := store.FederationBindingByProject(ctx, binding.ProjectID)
			require.NoError(t, err)
			assert.Equal(t, rebindTargetURL, converged.HubURL)
		})
	}
}

func TestRebindFederationReplicaDistinguishesReverseProxyPaths(t *testing.T) {
	const sourceURL = "https://hub.example/old-prefix"
	const targetURL = "https://hub.example/new-prefix"
	store, project, _ := prepareFederationRebind(t, sourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(sourceURL, false, false))

	result, err := replica.RebindFederationReplica(
		t.Context(), store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: targetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)

	require.NoError(t, err)
	assert.Equal(t, replica.FederationRebindStateRebound, result.State)
	assert.Equal(t, targetURL, result.Binding.HubURL)
}

func TestRebindFederationReplicaConvergesCanonicalTargetFromRawDefaultPort(t *testing.T) {
	const equivalentTargetURL = "https://hub.example:443/kata"
	ctx := t.Context()
	store, project, binding := prepareFederationRebind(t, rebindTargetURL)
	binding.HubURL = equivalentTargetURL
	binding.AllowInsecure = false
	_, err := store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(equivalentTargetURL, true, false))

	result, err := replica.RebindFederationReplica(
		ctx, store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)

	require.NoError(t, err)
	assert.Equal(t, replica.FederationRebindStateUnchanged, result.State)
	converged, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, rebindTargetURL, converged.HubURL)
}

func TestRebindFederationReplicaConvergesEveryDurableState(t *testing.T) {
	for _, tc := range []struct {
		name             string
		credentialTarget bool
		bindingTarget    bool
		managed          bool
		wantState        replica.FederationRebindState
	}{
		{name: "fully old", wantState: replica.FederationRebindStateRebound},
		{name: "credential first", credentialTarget: true, managed: true, wantState: replica.FederationRebindStateResumed},
		{name: "binding first", bindingTarget: true, managed: true, wantState: replica.FederationRebindStateResumed},
		{name: "fully target", credentialTarget: true, bindingTarget: true, managed: true, wantState: replica.FederationRebindStateUnchanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credentialURL, bindingURL := rebindSourceURL, rebindSourceURL
			if tc.credentialTarget {
				credentialURL = rebindTargetURL
			}
			if tc.bindingTarget {
				bindingURL = rebindTargetURL
			}
			store, project, originalBinding := prepareFederationRebind(t, bindingURL)
			credentials := daemontest.NewReplicaCredentialStore()
			credential := daemontest.RebindCredential(credentialURL, tc.credentialTarget, tc.managed)
			credentials.Put(project.UID, credential)
			fetchCalls := 0

			result, err := replica.RebindFederationReplica(
				t.Context(), store, credentials,
				replica.RebindFederationReplicaParams{
					ProjectID: project.ID,
					HubCatalog: config.CatalogDaemonConfig{ //nolint:gosec // contains a non-secret test sentinel
						Name: "primary-hub", URL: rebindTargetURL,
						Token:    "catalog-admin-secret",
						TokenEnv: "CATALOG_TOKEN_ENV",
					},
					FetchMetadata: func(_ context.Context, hubURL, token string, projectID int64) (api.ProjectFederationBody, error) {
						fetchCalls++
						assert.Equal(t, rebindTargetURL, hubURL)
						assert.Equal(t, "enrollment-secret", token)
						assert.Equal(t, int64(42), projectID)
						return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
					},
				},
			)

			require.NoError(t, err)
			assert.Equal(t, tc.wantState, result.State)
			wantPreviousURL := rebindSourceURL
			if tc.credentialTarget && tc.bindingTarget {
				wantPreviousURL = rebindTargetURL
			}
			assert.Equal(t, wantPreviousURL, result.PreviousHubURL)
			assert.Equal(t, 1, fetchCalls)
			storedCredential, found, readErr := credentials.FederationCredential(
				t.Context(), project.UID,
			)
			require.NoError(t, readErr)
			require.True(t, found)
			wantCredential := credential
			wantCredential.HubURL = rebindTargetURL
			wantCredential.AllowInsecure = false
			assert.Equal(t, wantCredential, storedCredential)
			storedBinding, readErr := store.FederationBindingByProject(t.Context(), project.ID)
			require.NoError(t, readErr)
			assert.Equal(t, rebindTargetURL, storedBinding.HubURL)
			assert.False(t, storedBinding.AllowInsecure)
			assert.Equal(t, originalBinding.ReplayHorizonEventID, storedBinding.ReplayHorizonEventID)
			assert.Equal(t, originalBinding.PullCursorEventID, storedBinding.PullCursorEventID)
			assert.Equal(t, originalBinding.PushCursorEventID, storedBinding.PushCursorEventID)
			assert.Equal(t, originalBinding.Actor, storedBinding.Actor)
			assert.Equal(t, originalBinding.PushEnabled, storedBinding.PushEnabled)
		})
	}
}

func TestRebindFederationReplicaConvergesLegacyCredentialOnlyInsecureState(t *testing.T) {
	ctx := t.Context()
	store, project, binding := prepareFederationRebind(t, rebindSourceURL)
	binding.AllowInsecure = false
	_, err := store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))

	result, err := replica.RebindFederationReplica(
		ctx, store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)

	require.NoError(t, err)
	assert.Equal(t, replica.FederationRebindStateRebound, result.State)
	assert.Equal(t, rebindTargetURL, result.Binding.HubURL)
	assert.False(t, result.Binding.AllowInsecure)
	credential, found, err := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, rebindTargetURL, credential.HubURL)
	assert.False(t, credential.AllowInsecure)
}

func TestRebindFederationReplicaRemoteValidationFailureLeavesLocalStateUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata api.ProjectFederationBody
		fetchErr error
	}{
		{name: "project ID mismatch", metadata: api.ProjectFederationBody{ProjectID: 43, ProjectUID: daemontest.ReplicaHubProjectUID}},
		{name: "project UID mismatch", metadata: api.ProjectFederationBody{ProjectID: 42, ProjectUID: daemontest.ReplicaLocalProjectUID}},
		{name: "enrollment rejected", fetchErr: replica.ErrFederationReplicaCredentialConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, project, originalBinding := prepareFederationRebind(t, rebindSourceURL)
			credentials := daemontest.NewReplicaCredentialStore()
			originalCredential := daemontest.RebindCredential(rebindSourceURL, false, false)
			credentials.Put(project.UID, originalCredential)

			_, err := replica.RebindFederationReplica(
				t.Context(), store, credentials,
				replica.RebindFederationReplicaParams{
					ProjectID:  project.ID,
					HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
					FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
						return tc.metadata, tc.fetchErr
					},
				},
			)

			require.Error(t, err)
			storedCredential, found, readErr := credentials.FederationCredential(t.Context(), project.UID)
			require.NoError(t, readErr)
			require.True(t, found)
			assert.Equal(t, originalCredential, storedCredential)
			storedBinding, readErr := store.FederationBindingByProject(t.Context(), project.ID)
			require.NoError(t, readErr)
			assert.Equal(t, originalBinding, storedBinding)
		})
	}
}

func TestRebindFederationReplicaResumesAfterBindingWriteFailure(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	params := replica.RebindFederationReplicaParams{
		ProjectID:  project.ID,
		HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
		FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
			return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
		},
	}

	_, err := replica.RebindFederationReplica(
		t.Context(), rebindFailingStore{Storage: store, err: errors.New("injected binding failure")},
		credentials, params,
	)
	require.ErrorContains(t, err, "injected binding failure")
	credentialAfterFailure, found, readErr := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, rebindTargetURL, credentialAfterFailure.HubURL)
	bindingAfterFailure, readErr := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, readErr)
	assert.Equal(t, rebindSourceURL, bindingAfterFailure.HubURL)

	result, err := replica.RebindFederationReplica(t.Context(), store, credentials, params)
	require.NoError(t, err)
	assert.Equal(t, replica.FederationRebindStateResumed, result.State)
	converged, readErr := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, readErr)
	assert.Equal(t, rebindTargetURL, converged.HubURL)
}

func TestRebindFederationReplicaCredentialFailureLeavesBindingUnchanged(t *testing.T) {
	store, project, originalBinding := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	credentials.ReplaceErr = errors.New("injected credential failure")

	_, err := replica.RebindFederationReplica(
		t.Context(), store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	storedBinding, readErr := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, readErr)
	assert.Equal(t, originalBinding, storedBinding)
}

func TestRebindFederationReplicaManagedCatalogMustMatch(t *testing.T) {
	store, project, originalBinding := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credential := daemontest.RebindCredential(rebindSourceURL, false, true)
	credentials.Put(project.UID, credential)
	fetchCalls := 0

	_, err := replica.RebindFederationReplica(
		t.Context(), store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "another-hub", URL: rebindTargetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				fetchCalls++
				return api.ProjectFederationBody{}, nil
			},
		},
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	assert.Zero(t, fetchCalls)
	storedCredential, found, readErr := credentials.FederationCredential(t.Context(), project.UID)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, credential, storedCredential)
	storedBinding, readErr := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, readErr)
	assert.Equal(t, originalBinding, storedBinding)
}

func TestRebindFederationReplicaPreservesCursorAdvancementDuringPreflight(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))

	result, err := replica.RebindFederationReplica(
		t.Context(), store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
			FetchMetadata: func(ctx context.Context, _ string, _ string, _ int64) (api.ProjectFederationBody, error) {
				require.NoError(t, store.AdvanceFederationPullCursor(ctx, project.ID, 25))
				require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, 26))
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)

	require.NoError(t, err)
	assert.Equal(t, int64(25), result.Binding.PullCursorEventID)
	assert.Equal(t, int64(26), result.Binding.PushCursorEventID)
}

func TestRebindFederationReplicaDrainsBeforePreparedLeave(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, project, originalBinding := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credential := daemontest.RebindCredential(rebindSourceURL, false, true)
	credentials.Put(project.UID, credential)
	fetchStarted := make(chan struct{})
	fetchRelease := make(chan struct{})
	rebindErr := make(chan error, 1)
	go func() {
		_, err := replica.RebindFederationReplica(
			ctx, store, credentials,
			replica.RebindFederationReplicaParams{
				ProjectID:  project.ID,
				HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
				FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
					close(fetchStarted)
					select {
					case <-fetchRelease:
						return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
					case <-ctx.Done():
						return api.ProjectFederationBody{}, ctx.Err()
					}
				},
			},
		)
		rebindErr <- err
	}()
	select {
	case <-fetchStarted:
	case <-ctx.Done():
		require.FailNow(t, "wait for rebind preflight", "error: %v", ctx.Err())
	}

	prepareDone := make(chan error, 1)
	var prepared atomic.Bool
	go func() {
		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")
		prepared.Store(true)
		prepareDone <- err
	}()
	//nolint:kennlint // sleeptest: The leave marks the stored credential from another goroutine and sends no signal.
	require.Eventually(t, func() bool {
		current, found, err := credentials.FederationCredential(ctx, project.UID)
		return err == nil && found && current.LeavePending
	}, time.Second, time.Millisecond)
	assert.False(t, prepared.Load(), "leave preparation returned before rebind drained")
	close(fetchRelease)

	select {
	case err := <-rebindErr:
		require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
	case <-ctx.Done():
		require.FailNow(t, "wait for rebind to observe leave", "error: %v", ctx.Err())
	}
	select {
	case err := <-prepareDone:
		require.NoError(t, err)
	case <-ctx.Done():
		require.FailNow(t, "wait for prepared leave", "error: %v", ctx.Err())
	}
	storedBinding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.False(t, storedBinding.UpdatedAt.Before(originalBinding.UpdatedAt))
	expectedBinding := originalBinding
	expectedBinding.PushEnabled = false
	expectedBinding.UpdatedAt = storedBinding.UpdatedAt
	assert.Equal(t, expectedBinding, storedBinding, "native prepare pauses writes while preserving binding identity and cursors")
}

func prepareFederationRebind(
	t *testing.T,
	bindingURL string,
) (db.Storage, db.Project, db.FederationBinding) {
	t.Helper()
	store := daemontest.OpenReplicaServiceStore(t)
	ctx := t.Context()
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	bindingTarget := bindingURL == rebindTargetURL
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: bindingURL, HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 10, PullCursorEventID: 11,
		PushEnabled: true, PushCursorEventID: 12,
		Actor: "sync-agent", AllowInsecure: !bindingTarget, Enabled: true,
	})
	require.NoError(t, err)
	return store, project, binding
}

// rebindToTarget runs the rebind an operator retries after a failed leave.
func rebindToTarget(t *testing.T, store db.Storage, credentials config.FederationCredentialStore, project db.Project) error {
	t.Helper()
	_, err := replica.RebindFederationReplica(
		t.Context(), store, credentials,
		replica.RebindFederationReplicaParams{
			ProjectID:  project.ID,
			HubCatalog: config.CatalogDaemonConfig{Name: "primary-hub", URL: rebindTargetURL},
			FetchMetadata: func(context.Context, string, string, int64) (api.ProjectFederationBody, error) {
				return api.ProjectFederationBody{ProjectID: 42, ProjectUID: project.UID}, nil
			},
		},
	)
	return err
}

// A leave whose hub revoke failed never touched local state, so releasing its
// preparation must make the replica rebindable without a daemon restart.
func TestAbortedFederationReplicaLeaveAllowsRebind(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
	require.NoError(t, err)
	require.ErrorIs(t, rebindToTarget(t, store, credentials, project), replica.ErrFederationReplicaLeavePending)

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))

	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
	require.NoError(t, rebindToTarget(t, store, credentials, project))
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, rebindTargetURL, binding.HubURL)
}

func TestPrepareFederationReplicaLeaveFencesMoveAfterPreflight(t *testing.T) {
	ctx := t.Context()
	store, source, sourceBinding := prepareFederationRebind(t, rebindSourceURL)
	sourceBinding.PushCursorEventID = 0
	_, err := store.UpsertFederationBinding(ctx, sourceBinding)
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "example-target")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: target.ID, Role: db.FederationRoleSpoke,
		HubURL: rebindSourceURL, HubProjectID: 43, HubProjectUID: target.UID,
		ReplayHorizonEventID: 1, Actor: "sync-agent", AllowInsecure: true,
		Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID, Title: "move during leave", Author: "worker",
	})
	require.NoError(t, err)

	gate := &rebindLeaveValidationBarrierStore{
		Storage: store, validated: make(chan struct{}), resume: make(chan struct{}),
	}
	credentials := daemontest.NewReplicaCredentialStore()
	prepared := make(chan error, 1)
	go func() {
		_, err := replica.PrepareFederationReplicaLeave(ctx, gate, credentials, source.ID, "move-race")
		prepared <- err
	}()
	select {
	case <-gate.validated:
	case err := <-prepared:
		t.Fatalf("leave preparation stopped before its preflight barrier: %v", err)
	case <-time.After(time.Second):
		t.Fatal("leave preflight did not reach the barrier")
	}

	moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Event)
	close(gate.resume)

	select {
	case err := <-prepared:
		require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush,
			"leave must revalidate and durably fence a move committed after its read-only preflight")
	case <-time.After(time.Second):
		t.Fatal("leave preparation did not finish after the raced move")
	}
	binding, err := store.FederationBindingByProject(ctx, source.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled, "a refused leave must restore native push")
	_, found, err := credentials.FederationCredential(ctx, source.UID)
	require.NoError(t, err)
	assert.False(t, found, "a refused leave must remove its temporary recovery credential")
}

func TestPrepareNativeLeaveFailureReleasesReplicaMutexBeforeGateWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credential := daemontest.RebindCredential(rebindSourceURL, false, false)
	credentials.Put(project.UID, credential)
	baseline := config.FederationManagedCredentialReservation{
		ProjectUID: project.UID,
		Credential: credential,
	}

	releaseProjectGate, err := federationcoord.BeginRebind(
		ctx, federationcoord.Key(store.InstanceUID(), project.ID), store, project.ID,
	)
	require.NoError(t, err)
	projectGateReleased := false
	releaseGate := func() {
		if !projectGateReleased {
			releaseProjectGate()
			projectGateReleased = true
		}
	}
	fenceEntered := make(chan struct{})
	fenceRelease := make(chan struct{})
	fencedStore := &rebindFailingLeaveFenceStore{
		Storage: store, fenceEntered: fenceEntered, fenceRelease: fenceRelease,
	}
	prepareDone := make(chan error, 1)
	go func() {
		_, prepareErr := replica.PrepareFederationReplicaLeave(
			ctx, fencedStore, credentials, project.ID, "gate-wait-failure",
		)
		prepareDone <- prepareErr
	}()
	var prepareFinished bool
	var operationDone chan error
	var operationFinished bool
	t.Cleanup(func() {
		releaseGate()
		if !prepareFinished {
			select {
			case <-prepareDone:
			case <-time.After(time.Second):
			}
		}
		if operationDone != nil && !operationFinished {
			select {
			case <-operationDone:
			case <-time.After(time.Second):
			}
		}
	})
	select {
	case <-fenceEntered:
	case <-ctx.Done():
		t.Fatalf("native leave did not reach its fence: %v", ctx.Err())
	}

	operationDone = make(chan error, 1)
	go func() {
		finish, beginErr := replica.BeginFederationReplicaHubOperation(
			ctx, store, credentials, project.Name, baseline,
		)
		if beginErr == nil {
			_, beginErr = finish(ctx, 0)
		}
		operationDone <- beginErr
	}()
	close(fenceRelease)
	select {
	case operationErr := <-operationDone:
		operationFinished = true
		require.ErrorIs(t, operationErr, replica.ErrFederationReplicaReservationChanged)
	case <-ctx.Done():
		t.Fatalf("native leave cleanup held the global replica mutex while waiting for the project gate: %v", ctx.Err())
	}

	releaseGate()
	select {
	case prepareErr := <-prepareDone:
		prepareFinished = true
		require.ErrorContains(t, prepareErr, "injected native leave fence failure")
	case <-ctx.Done():
		t.Fatalf("failed native leave cleanup did not finish: %v", ctx.Err())
	}
}

func TestAbortNativeFederationReplicaLeaveRestoresBindingAfterRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, project, original := prepareFederationRebind(t, rebindSourceURL)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, credentials.StoreFederationCredential(
		t.Context(), project.UID, daemontest.RebindCredential(rebindSourceURL, false, false),
	))

	prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "restart-abort")
	require.NoError(t, err)
	fenced, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.False(t, fenced.PushEnabled, "leave preparation must pause native push before the hub revoke")

	// A daemon restart clears the transition registry but leaves the credential
	// file and database binding in place for the client's abort request.
	replica.ForgetFederationReplicaTransitionsForTest(store)
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))

	restored, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	assert.Equal(t, original.Enabled, restored.Enabled)
	assert.Equal(t, original.PushEnabled, restored.PushEnabled)
	assert.Equal(t, original.PullCursorEventID, restored.PullCursorEventID)
	assert.Equal(t, original.PushCursorEventID, restored.PushCursorEventID)
}

func TestAbortNativeLeaveDoesNotHoldReplicaMutexWhileWaitingForGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credential := daemontest.RebindCredential(rebindSourceURL, false, false)
	credentials.Put(project.UID, credential)
	prepared, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "abort-gate-wait")
	require.NoError(t, err)

	releaseProjectGate, err := federationcoord.BeginRebind(
		ctx, federationcoord.Key(store.InstanceUID(), project.ID), store, project.ID,
	)
	require.NoError(t, err)
	projectGateReleased := false
	releaseGate := func() {
		if !projectGateReleased {
			releaseProjectGate()
			projectGateReleased = true
		}
	}
	abortDone := make(chan error, 1)
	go func() {
		abortDone <- replica.AbortFederationReplicaLeave(
			ctx, store, credentials, project.ID, prepared.PreparationID,
		)
	}()
	var abortFinished bool
	var operationDone chan error
	var operationFinished bool
	t.Cleanup(func() {
		releaseGate()
		if !abortFinished {
			select {
			case <-abortDone:
			case <-time.After(time.Second):
			}
		}
		if operationDone != nil && !operationFinished {
			select {
			case <-operationDone:
			case <-time.After(time.Second):
			}
		}
	})

	operationDone = make(chan error, 1)
	go func() {
		finish, beginErr := replica.BeginFederationReplicaHubOperation(
			ctx, store, credentials, project.Name,
			config.FederationManagedCredentialReservation{
				ProjectUID: project.UID,
				Credential: credential,
			},
		)
		if beginErr == nil {
			_, beginErr = finish(ctx, 0)
		}
		operationDone <- beginErr
	}()
	select {
	case operationErr := <-operationDone:
		operationFinished = true
		require.ErrorIs(t, operationErr, replica.ErrFederationReplicaLeavePending)
	case <-ctx.Done():
		t.Fatalf("native leave abort held the global replica mutex while waiting for the project gate: %v", ctx.Err())
	}

	releaseGate()
	select {
	case abortErr := <-abortDone:
		abortFinished = true
		require.NoError(t, abortErr)
	case <-ctx.Done():
		t.Fatalf("native leave abort did not finish: %v", ctx.Err())
	}
}

func TestNativeFederationReplicaLeavePreparationBlocksRebindAfterRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credential := daemontest.RebindCredential(rebindSourceURL, false, false)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, credentials.StoreFederationCredential(
		t.Context(), project.UID, credential,
	))

	prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "restart-pending")
	require.NoError(t, err)
	replica.ForgetFederationReplicaTransitionsForTest(store)

	require.ErrorIs(t, rebindToTarget(t, store, credentials, project), replica.ErrFederationReplicaLeavePending)
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))
	require.NoError(t, rebindToTarget(t, store, credentials, project))
}

func TestNativeFederationReplicaLeavePreparationBlocksEnsureAfterRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, project, original := prepareFederationRebind(t, rebindSourceURL)
	credential := daemontest.RebindCredential(rebindSourceURL, false, false)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), project.UID, credential))
	prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "ensure-after-restart")
	require.NoError(t, err)
	replica.ForgetFederationReplicaTransitionsForTest(store)

	_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, replica.EnsureFederationReplicaParams{
		HubURL: original.HubURL, HubProjectID: original.HubProjectID, HubProjectUID: project.UID,
		ProjectName: project.Name, ReplayHorizonEventID: original.ReplayHorizonEventID,
		Credential: credential, PushEnabled: original.PushEnabled,
	})
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))
}

func TestAbortNativeFederationReplicaLeaveRetainsOtherPreparationAfterRestart(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := config.DefaultFederationCredentialStore()
	require.NoError(t, credentials.StoreFederationCredential(
		t.Context(), project.UID, daemontest.RebindCredential(rebindSourceURL, false, false),
	))
	first, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "restart-first")
	require.NoError(t, err)
	second, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "restart-second")
	require.NoError(t, err)
	replica.ForgetFederationReplicaTransitionsForTest(store)

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, first.PreparationID))
	assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"the remaining persisted preparation must reestablish its in-memory fence after restart")
	require.ErrorIs(t, rebindToTarget(t, store, credentials, project), replica.ErrFederationReplicaLeavePending)

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, second.PreparationID))
	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
}

func TestAbortFederationReplicaLeaveKeepsLeaveThatMustFinish(t *testing.T) {
	for _, tc := range []struct {
		name    string
		managed bool
		started func(*testing.T, db.Storage, db.Project)
	}{
		// Preparation durably marks a config-managed reservation; only
		// finishing the leave may clear that marker.
		{name: "durable managed marker", managed: true},
		{name: "binding detached", started: func(t *testing.T, store db.Storage, project db.Project) {
			_, err := store.LeaveFederationReplica(t.Context(), project.ID)
			require.NoError(t, err)
		}},
		{name: "project archived", started: func(t *testing.T, store db.Storage, project db.Project) {
			_, _, err := store.RemoveProject(t.Context(), db.RemoveProjectParams{
				ProjectID: project.ID, Actor: "sync-agent", Force: true, SkipFederationRelay: true,
			})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, project, _ := prepareFederationRebind(t, rebindSourceURL)
			credentials := daemontest.NewReplicaCredentialStore()
			credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, tc.managed))
			prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
			require.NoError(t, err)
			if tc.started != nil {
				tc.started(t, store, project)
			}

			err = replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID)

			require.ErrorIs(t, err, replica.ErrFederationReplicaLeaveStarted)
			assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
		})
	}
}

// Abort releases only the preparation it names. Retrying an abort whose
// response was lost, or naming an unknown preparation, must not release another
// client's leave, which may still revoke and tear down.
func TestAbortFederationReplicaLeaveReleasesOnlyItsPreparation(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	first, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
	require.NoError(t, err)
	second, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, first.PreparationID))
	}
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, "unknown-preparation"))
	assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"the second preparation must keep the mapping pending")

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, second.PreparationID))
	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
}

// A client that lost a prepare response retries prepare with the preparation ID
// it chose. Both calls hold the same preparation, so one abort releases it.
func TestAbortFederationReplicaLeaveReleasesRetriedPreparation(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	for range 2 {
		prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "client-preparation")
		require.NoError(t, err)
		require.Equal(t, "client-preparation", prepared.PreparationID)
	}

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, "client-preparation"))

	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
	require.NoError(t, rebindToTarget(t, store, credentials, project))
}

// Every daemon service in a process shares the leave registry. Two stores whose
// projects have the same database-local ID, preparing under the same
// preparation ID, must not release each other's preparation.
func TestAbortFederationReplicaLeaveStaysWithinItsStore(t *testing.T) {
	first, firstProject, _ := prepareFederationRebind(t, rebindSourceURL)
	second, secondProject, _ := prepareFederationRebind(t, rebindSourceURL)
	require.Equal(t, firstProject.ID, secondProject.ID)
	require.NotEqual(t, first.InstanceUID(), second.InstanceUID())
	firstCredentials := daemontest.NewReplicaCredentialStore()
	firstCredentials.Put(firstProject.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	secondCredentials := daemontest.NewReplicaCredentialStore()
	secondCredentials.Put(secondProject.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	_, err := replica.PrepareFederationReplicaLeave(t.Context(), first, firstCredentials, firstProject.ID, "shared-preparation")
	require.NoError(t, err)
	_, err = replica.PrepareFederationReplicaLeave(t.Context(), second, secondCredentials, secondProject.ID, "shared-preparation")
	require.NoError(t, err)

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), second, secondCredentials, secondProject.ID, "shared-preparation"))

	assert.False(t, replica.FederationReplicaMappingSuppressed(second, secondProject.Name))
	assert.True(t, replica.FederationReplicaMappingSuppressed(first, firstProject.Name),
		"another store's abort must not release this store's preparation")
	require.ErrorIs(t, rebindToTarget(t, first, firstCredentials, firstProject), replica.ErrFederationReplicaLeavePending)
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), first, firstCredentials, firstProject.ID, "shared-preparation"))
	assert.False(t, replica.FederationReplicaMappingSuppressed(first, firstProject.Name))
}

// The leave registry keys a manually enrolled spoke by its project name, and a
// project can be renamed while its leave is prepared. Abort must still release
// the preparation, and only through the project that prepared it.
func TestAbortFederationReplicaLeaveAfterProjectRename(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, daemontest.RebindCredential(rebindSourceURL, false, false))
	other, err := store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
	require.NoError(t, err)
	_, err = store.RenameProject(t.Context(), project.ID, "renamed-project")
	require.NoError(t, err)

	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, other.ID, prepared.PreparationID))
	assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"another project's abort must not release this preparation")
	require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))

	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"configuration that reuses the old name must not stay suppressed")
	_, err = store.RenameProject(t.Context(), project.ID, project.Name)
	require.NoError(t, err)
	require.NoError(t, rebindToTarget(t, store, credentials, project))
}

// Provider-backed and config-managed preparations durably mark the
// reservation, so abort must refuse them however the registry is keyed and
// even after a daemon restart has emptied it.
func TestAbortFederationReplicaLeaveRefusesDurablyMarkedLeave(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider bool
		restart  bool
	}{
		{name: "provider-backed preparation", provider: true},
		{name: "config-managed preparation after restart", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, project, _ := prepareFederationRebind(t, rebindSourceURL)
			credentials := daemontest.NewReplicaCredentialStore()
			credential := daemontest.RebindCredential(rebindSourceURL, false, true)
			if tc.provider {
				credential.Provider = &config.FederationProviderCredential{
					RequestID: uuid.New(), Command: []string{"example-credential-provider"},
					Intent: "collaborate", SpokeInstanceUID: store.InstanceUID(),
					LocalProjectUID: project.UID, HubProjectUID: project.UID,
					EnrollmentID: 7, Status: "ready",
				}
			}
			credentials.Put(project.UID, credential)
			prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
			require.NoError(t, err)
			if tc.restart {
				replica.ForgetFederationReplicaTransitionsForTest(store)
			}

			err = replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID)

			require.ErrorIs(t, err, replica.ErrFederationReplicaLeaveStarted)
			current, found, readErr := credentials.FederationCredential(t.Context(), project.UID)
			require.NoError(t, readErr)
			require.True(t, found)
			assert.True(t, current.LeavePending, "abort must not clear the durable leave marker")
		})
	}
}

// A preparation canceled while it drains an earlier hub operation never reached
// its client, so the daemon releases it: a retried leave can then be aborted.
func TestCanceledFederationReplicaLeavePreparationIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, project, _ := prepareFederationRebind(t, rebindSourceURL)
		credentials := daemontest.NewReplicaCredentialStore()
		credential := daemontest.RebindCredential(rebindSourceURL, false, false)
		credentials.Put(project.UID, credential)

		cancelPrepareWhileDraining(t, store, credentials, project, credential, prepareHooks{})

		assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
			"a canceled preparation must not keep the mapping blocked")
		prepared, err := replica.PrepareFederationReplicaLeave(t.Context(), store, credentials, project.ID, "")
		require.NoError(t, err)
		require.NoError(t, replica.AbortFederationReplicaLeave(t.Context(), store, credentials, project.ID, prepared.PreparationID))
		assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
		require.NoError(t, rebindToTarget(t, store, credentials, project))
	})
}

// A leave that completes before or during a canceled preparation stays left,
// so configuration cannot re-create the mapping the operator left.
func TestCanceledFederationReplicaLeavePreparationKeepsCompletedLeave(t *testing.T) {
	for _, tc := range []struct {
		name          string
		whileDraining bool
	}{
		{name: "leave completed before the retried preparation"},
		{name: "leave completed while the preparation drains", whileDraining: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, project, _ := prepareFederationRebind(t, rebindSourceURL)
				credentials := daemontest.NewReplicaCredentialStore()
				credential := daemontest.RebindCredential(rebindSourceURL, false, false)
				credentials.Put(project.UID, credential)
				completeLeave := func() {
					_, err := replica.LeaveFederationReplica(t.Context(), store, credentials, nil, project.ID)
					require.NoError(t, err)
				}
				hooks := prepareHooks{beforePrepare: completeLeave}
				if tc.whileDraining {
					hooks = prepareHooks{whileDraining: completeLeave}
				}

				cancelPrepareWhileDraining(t, store, credentials, project, credential, hooks)

				assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
					"a canceled preparation must not erase a completed leave")
			})
		})
	}
}

// prepareHooks run around the preparation that cancelPrepareWhileDraining
// cancels.
type prepareHooks struct {
	beforePrepare func()
	whileDraining func()
}

// cancelPrepareWhileDraining starts a hub operation, then cancels a leave
// preparation while it waits for that operation to drain. Call it inside a
// synctest bubble.
func cancelPrepareWhileDraining(
	t *testing.T,
	store db.Storage,
	credentials *daemontest.ReplicaCredentialStore,
	project db.Project,
	credential config.FederationCredential,
	hooks prepareHooks,
) {
	t.Helper()
	endOperation, err := replica.BeginFederationReplicaHubOperation(
		t.Context(), store, credentials, project.Name,
		config.FederationManagedCredentialReservation{ProjectUID: project.UID, Credential: credential},
	)
	require.NoError(t, err)
	if hooks.beforePrepare != nil {
		hooks.beforePrepare()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prepareErr := make(chan error, 1)
	go func() {
		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")
		prepareErr <- err
	}()
	synctest.Wait()
	require.True(t, replica.FederationReplicaLeavePreparedForTest(store, project.Name),
		"prepare must hold its preparation while the hub operation drains")
	select {
	case err := <-prepareErr:
		require.FailNow(t, "prepare returned before the hub operation drained", "error: %v", err)
	default:
	}
	if hooks.whileDraining != nil {
		hooks.whileDraining()
	}
	cancel()
	require.ErrorIs(t, <-prepareErr, context.Canceled)
	_, err = endOperation(t.Context(), 0)
	require.NoError(t, err)
}

func TestRebindFederationReplicaBusyHub(t *testing.T) {
	store, project, _ := prepareFederationRebind(t, rebindSourceURL)
	credentials := daemontest.NewReplicaCredentialStore()
	originalCredential := daemontest.RebindCredential(rebindSourceURL, false, false)
	credentials.Put(project.UID, originalCredential)
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(429)
		_, _ = w.Write([]byte("Rate exceeded."))
	}))
	t.Cleanup(hub.Close)
	// Top-level tests run serially; parallel tests wait until this test and its
	// server cleanup finish before they can use the default transport.
	previousTransport := http.DefaultTransport
	http.DefaultTransport = hub.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	server := daemontest.StartTestServer(t, httpd.Config{DB: store, FederationCredentials: credentials, FederationCatalog: []config.CatalogDaemonConfig{{Name: "primary-hub", URL: hub.URL, AllowInsecure: true}}})
	path := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/rebind", project.ID)
	resp, raw := daemontest.DoReq(t, server, http.MethodPost, path, map[string]any{"hub_catalog": "primary-hub"}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 429, "server_busy")
}
