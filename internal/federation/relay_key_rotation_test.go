package federation_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
)

type failingTransitionHistory struct {
	db.Storage
	err error
}

func (s failingTransitionHistory) RootKeyTransitions(context.Context, string) ([]db.RootKeyTransition, error) {
	return nil, s.err
}

func retryAfterInError(err error) time.Duration {
	if status, ok := err.(*federation.HubStatusError); ok { //nolint:errorlint // Walk each error in the tree.
		return status.RetryAfter
	}
	switch wrapped := err.(type) { //nolint:errorlint // Walk each error in the tree.
	case interface{ Unwrap() []error }:
		for _, child := range wrapped.Unwrap() {
			if delay := retryAfterInError(child); delay > 0 {
				return delay
			}
		}
	case interface{ Unwrap() error }:
		return retryAfterInError(wrapped.Unwrap())
	}
	return 0
}

func TestRelayRecoveryUsesCheckpointSigningKey(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			syncRelayMatrixNode(t, relay)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			checkpoint, err := root.store.(db.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.store)
			require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
			syncRelayMatrixNode(t, relay)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			checkpoint, err = root.store.(db.RelayResetStore).CreateRelayReset(db.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.signer)
			require.NoError(t, err)
			require.NoError(t, relay.store.(db.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.serve(t)
			old, err := root.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: old.ProjectUID, AuthorityUID: old.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			transition, err := db.SignRootKeyTransition(old, next, root.signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.store.RotateRootAuthority(ctx, transition))
			root.useRootKey(t, private)
			var servedOldKey atomic.Bool
			inner := *root.handler.Load()
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/federation/relay/reset") {
					inner.ServeHTTP(w, r)
					return
				}
				recorder := httptest.NewRecorder()
				r.Header.Set("Accept-Encoding", "identity")
				inner.ServeHTTP(recorder, r)
				var served db.RelayResetCheckpoint
				if recorder.Code == http.StatusOK && json.Unmarshal(recorder.Body.Bytes(), &served) == nil && served.Manifest.KeyID == old.KeyID {
					servedOldKey.Store(true)
				}
				for key, values := range recorder.Header() {
					for _, value := range values {
						w.Header().Add(key, value)
					}
				}
				w.WriteHeader(recorder.Code)
				_, _ = w.Write(recorder.Body.Bytes())
			})
			root.handler.Store(&handler)
			active, err := root.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			require.Equal(t, next.KeyID, active.KeyID)
			queued, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Queued edit", Author: relay.account})
			require.NoError(t, err)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			require.True(t, servedOldKey.Load(), "recovery fetched the checkpoint signed by the retired key")
			syncRelayMatrixNode(t, relay)
			_, err = root.store.IssueByUID(ctx, queued.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

// R3/A5: the ordinary enrolled connection forwards an unchanged signed key
// transition from root through a personal hub to a leaf. Old proof stays valid.
func TestRelaySignedKeyRotationPropagates(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := newRelayMatrixNode(t, backend, "company-member")
			personal := newRelayMatrixNode(t, backend, "personal-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.project = project
			_, err = root.store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
			original := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.store.PinRootAuthority(t.Context(), original))
			enrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			enrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
			issue, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Keep the first key's creation proof"})
			require.NoError(t, err)
			syncRelayMatrixNode(t, personal)
			syncRelayMatrixNode(t, leaf)
			oldProof, err := root.store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
			require.NoError(t, err)
			nextPublic, nextPrivate, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(nextPublic), PublicKey: nextPublic}
			transition, err := db.SignRootKeyTransition(original, next, root.signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.store.RotateRootAuthority(t.Context(), transition))
			root.useRootKey(t, nextPrivate)
			comment, _, err := root.store.CreateComment(db.WithRootAttribution(t.Context(), db.RootAttributionSigner{AuthorityUID: original.AuthorityUID, PrivateKey: nextPrivate}, root.account), db.CreateCommentParams{IssueID: issue.ID, Author: "source-agent", Body: "Proof issued by the replacement key"})
			require.NoError(t, err)
			syncRelayMatrixNode(t, personal)
			syncRelayMatrixNode(t, leaf)
			for _, node := range []*relayMatrixNode{root, personal, leaf} {
				pin, err := node.store.RootAuthority(t.Context(), project.UID)
				require.NoError(t, err)
				require.Equal(t, next, pin)
				history, err := node.store.RootKeyTransitions(t.Context(), project.UID)
				require.NoError(t, err)
				require.Equal(t, []db.RootKeyTransition{transition}, history)
				proof, err := node.store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
				require.NoError(t, err)
				require.Equal(t, oldProof, proof)
				require.NoError(t, db.VerifyRootReceipt(original, proof))
				proof, err = node.store.EntityAttribution(t.Context(), project.UID, "comment", comment.UID)
				require.NoError(t, err)
				require.NoError(t, db.VerifyRootReceipt(next, proof))
			}
		})
	}
}

func TestRelayRecoversRootRestoredBeforeKeyRotation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			secondRelay := newRelayMatrixNode(t, backend, "second-relay")
			enrollRelayMatrixReplica(t, root, secondRelay, "second-project", true)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, secondRelay)
			records := collectPreparedRelayBackupRecords(t, root.store)
			original, err := root.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			originalPrivate := root.signer.PrivateKey
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: root.project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			transition, err := db.SignRootKeyTransition(original, next, root.signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.store.RotateRootAuthority(ctx, transition))
			root.useRootKey(t, private)
			syncRelayMatrixNode(t, relay)
			lastPublic, lastPrivate, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			last := db.RootKeyPin{ProjectUID: root.project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(lastPublic), PublicKey: lastPublic}
			secondTransition, err := db.SignRootKeyTransition(next, last, private)
			require.NoError(t, err)
			require.NoError(t, root.store.RotateRootAuthority(ctx, secondTransition))
			root.useRootKey(t, lastPrivate)
			syncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.store = restored
			root.useRootKey(t, lastPrivate)
			root.serve(t)
			second, _, err := relay.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.project.ID, Title: "Second edit", Author: relay.account})
			require.NoError(t, err)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			historyErr := errors.New("transition history unavailable")
			err = federation.SyncFederationOnce(ctx, failingTransitionHistory{Storage: relay.store, err: historyErr}, binding, relay.credential)
			require.ErrorIs(t, err, historyErr)
			require.ErrorContains(t, err, "root_signing_key_conflict")
			originalHandler := *root.handler.Load()
			for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable, http.StatusTooManyRequests} {
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/relay/root-key-transitions") {
						if status == http.StatusTooManyRequests {
							w.Header().Set("Retry-After", "120")
						}
						http.Error(w, "offer rejected", status)
						return
					}
					originalHandler.ServeHTTP(w, r)
				})
				var handler http.Handler = h
				root.handler.Store(&handler)
				err := federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
				require.ErrorContains(t, err, "root_signing_key_conflict")
				require.ErrorContains(t, err, "relay root-key offer failed")
				require.ErrorContains(t, err, "offer rejected")
				if status == http.StatusTooManyRequests {
					require.Equal(t, 2*time.Minute, retryAfterInError(err))
				}
				current, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.False(t, current.RelayConfig.UpstreamRevoked, "offer status %d", status)
				relayConfig := *current.RelayConfig
				relayConfig.UpstreamRevoked = false
				_, err = relay.store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
				require.NoError(t, err)
			}
			for _, revoked := range []bool{false, true} {
				offerSeen := false
				h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/relay/root-key-transitions") {
						offerSeen = true
						// An older hub has no registered offer route, so its authentication
						// middleware treats the relay credential as an API token.
						r = r.Clone(r.Context())
						r.URL.Path += "-missing"
					} else if revoked && offerSeen {
						http.Error(w, "grant revoked", http.StatusForbidden)
						return
					}
					originalHandler.ServeHTTP(w, r)
				})
				var handler http.Handler = h
				root.handler.Store(&handler)
				err := federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
				require.ErrorContains(t, err, "root_signing_key_conflict")
				require.True(t, offerSeen)
				if revoked {
					require.ErrorContains(t, err, "grant revoked")
				} else {
					require.ErrorContains(t, err, "token_invalid")
					syncRelayMatrixNode(t, leaf)
				}
				current, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.Equal(t, revoked, current.RelayConfig.UpstreamRevoked)
				relayConfig := *current.RelayConfig
				relayConfig.UpstreamRevoked = false
				_, err = relay.store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
				require.NoError(t, err)
			}
			offerAccepted := false
			h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/relay/root-key-transitions") {
					offerAccepted = true
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if offerAccepted {
					http.Error(w, "grant revoked after offer", http.StatusForbidden)
					return
				}
				originalHandler.ServeHTTP(w, r)
			})
			var postOfferHandler http.Handler = h
			root.handler.Store(&postOfferHandler)
			err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
			require.True(t, offerAccepted)
			require.ErrorContains(t, err, "grant revoked after offer")
			current, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.True(t, current.RelayConfig.UpstreamRevoked)
			relayConfig := *current.RelayConfig
			relayConfig.UpstreamRevoked = false
			_, err = relay.store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
			require.NoError(t, err)
			root.handler.Store(&originalHandler)
			require.NoError(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			syncRelayMatrixNode(t, secondRelay)
			_, err = restored.IssueByUID(ctx, second.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			pin, err := restored.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			require.Equal(t, last, pin)
			history, err := restored.RootKeyTransitions(ctx, root.project.UID)
			require.NoError(t, err)
			require.ElementsMatch(t, []db.RootKeyTransition{transition, secondTransition}, history)

			root.useRootKey(t, originalPrivate)
			grants, err := restored.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			var relayGrantID int64
			for _, grant := range grants {
				if grant.SpokeInstanceUID == relay.store.InstanceUID() {
					relayGrantID = grant.ID
				}
			}
			require.NotZero(t, relayGrantID)
			authenticatedHandler := *root.handler.Load()
			offerSeen := false
			h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/relay/root-key-transitions") {
					offerSeen = true
					if err := restored.RevokeFederationEnrollment(r.Context(), relayGrantID); err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					r = r.Clone(r.Context())
					r.URL.Path += "-missing"
				}
				authenticatedHandler.ServeHTTP(w, r)
			})
			var handler http.Handler = h
			root.handler.Store(&handler)
			err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
			require.ErrorContains(t, err, "root_signing_key_conflict")
			require.True(t, offerSeen)
			current, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.True(t, current.RelayConfig.UpstreamRevoked)
			_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
			require.Error(t, err)
		})
	}
}

func TestRelayRootKeyTransitionOfferRejectsInvalidRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRecoveryRoot(t, backend)
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			original, err := root.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: original.ProjectUID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			valid, err := db.SignRootKeyTransition(original, next, root.signer.PrivateKey)
			require.NoError(t, err)
			otherPublic, _, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			other := db.RootKeyPin{ProjectUID: original.ProjectUID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(otherPublic), PublicKey: otherPublic}
			short, err := db.SignRootKeyTransition(original, other, root.signer.PrivateKey)
			require.NoError(t, err)
			forged := valid
			forged.Signature = append([]byte(nil), valid.Signature...)
			forged.Signature[0] ^= 1
			root.useRootKey(t, private)
			offer := func(upstream, downstream *relayMatrixNode, transition db.RootKeyTransition) {
				t.Helper()
				body, err := json.Marshal(map[string]any{"transitions": []db.RootKeyTransition{transition}})
				require.NoError(t, err)
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", upstream.http.URL, upstream.project.ID), bytes.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer "+downstream.credential.Token)
				response, err := upstream.http.Client().Do(request)
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.Equal(t, http.StatusConflict, response.StatusCode)
				pin, err := upstream.store.RootAuthority(ctx, original.ProjectUID)
				require.NoError(t, err)
				require.Equal(t, original, pin)
			}
			offer(root, relay, short)
			offer(root, relay, forged)
			offer(relay, leaf, valid)
			raw, err := json.Marshal(map[string]any{"transitions": []db.RootKeyTransition{valid}})
			require.NoError(t, err)
			invalidRaw, err := json.Marshal(map[string]any{"transitions": []db.RootKeyTransition{short}})
			require.NoError(t, err)
			largeBody := append(invalidRaw, bytes.Repeat([]byte(" "), 1<<20)...)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.http.URL, root.project.ID), bytes.NewReader(largeBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+relay.credential.Token)
			resp, err := root.http.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusConflict, resp.StatusCode)
			for _, body := range []string{
				strings.Replace(string(raw), `"version":`, `"unknown":1,"version":`, 1),
				strings.Replace(string(raw), `"project_uid":`, `"unknown":1,"project_uid":`, 1),
			} {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.http.URL, root.project.ID), strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+relay.credential.Token)
				resp, err := root.http.Client().Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				pin, err := root.store.RootAuthority(ctx, root.project.UID)
				require.NoError(t, err)
				require.Equal(t, original, pin)
			}
			grants, err := root.store.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			require.Len(t, grants, 1)
			require.NoError(t, root.store.RevokeFederationEnrollment(ctx, grants[0].ID))
			req, err = http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.http.URL, root.project.ID), bytes.NewReader(raw))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+relay.credential.Token)
			resp, err = root.http.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			pin, err := root.store.RootAuthority(ctx, root.project.UID)
			require.NoError(t, err)
			require.Equal(t, original, pin)
		})
	}
}

func TestRelayRootKeyTransitionSignedOffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		routes := new(docbankFixtureRoutes)
		previous, previousRemote := http.DefaultTransport, httpurl.RemoteTransport
		http.DefaultTransport, httpurl.RemoteTransport = routes, routes
		t.Cleanup(func() { http.DefaultTransport, httpurl.RemoteTransport = previous, previousRemote })
		root := newRecoveryRoot(t, "sqlite")
		root.http = routes.replace(t, root.http, "root.example.com")
		relay := newRelayMatrixNode(t, "sqlite", "relay-member")
		relay.http = routes.replace(t, relay.http, "relay.example.com")
		enrollRelayMatrixReplica(t, root, relay, "relay-project", true)
		pin, err := root.store.RootAuthority(t.Context(), root.project.UID)
		require.NoError(t, err)
		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		next := db.RootKeyPin{ProjectUID: pin.ProjectUID, AuthorityUID: pin.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
		transition, err := db.SignRootKeyTransition(pin, next, root.signer.PrivateKey)
		require.NoError(t, err)
		history := []db.RootKeyTransition{transition}
		pin = next
		t.Setenv("TEST_ROOT_OFFER_SIGNING_KEY", strings.Repeat("a", 64))
		source := signingpolicy.Source{KeyID: "root-offer", KeyEnv: "TEST_ROOT_OFFER_SIGNING_KEY", HubURL: root.http.URL}
		enrollment, err := root.store.AuthorizeFederationToken(t.Context(), relay.credential.Token, root.project.ID, "push")
		require.NoError(t, err)
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		verifier, err := federationsigning.NewVerifier(root.http.URL, []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.ID}}, state)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, verifier.Close()) })
		root.signer.PrivateKey = private
		server := daemon.NewServer(daemon.ServerConfig{DB: root.store, FederationCredentials: root.credentials, RootSigning: daemon.NewRootSigning(root.signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, FederationSigning: verifier, FederationSigningRequired: true})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		handler := server.Handler()
		root.handler.Store(&handler)
		client, err := federation.NewClient(t.Context(), root.http.URL, relay.credential.Token, clientpkg.Opts{FederationSigning: &source})
		require.NoError(t, err)
		time.Sleep(federationsigning.Quarantine)
		require.NoError(t, client.OfferRootKeyTransitions(t.Context(), root.project.ID, history))
		recovered, err := root.store.RootAuthority(t.Context(), root.project.UID)
		require.NoError(t, err)
		require.Equal(t, pin, recovered)
	})
}
