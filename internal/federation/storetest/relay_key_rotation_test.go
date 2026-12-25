package storetest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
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
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			checkpoint, err := root.Store.(feddb.RelayResetStore).CreateRelayReset(ctx, binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			require.NoError(t, relay.Store.(feddb.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, checkpoint.Manifest, checkpoint.Snapshot, checkpoint.Translation))
			federationtest.SyncRelayMatrixNode(t, relay)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			later, err := root.Store.(feddb.RelayResetStore).CreateRelayReset(feddb.WithRelayRequestedEpoch(ctx, binding.RelayConfig.ResetEpoch+1), binding.RelayConfig.BindingUID, root.Signer)
			require.NoError(t, err)
			require.NoError(t, relay.Store.(feddb.RelayResetStore).InstallRelayReset(ctx, binding.RelayConfig.BindingUID, later.Manifest, later.Snapshot, later.Translation))
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			old, err := root.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.Equal(t, old.KeyID, checkpoint.Manifest.KeyID)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: old.ProjectUID, AuthorityUID: old.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			transition, err := feddb.SignRootKeyTransition(old, next, root.Signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.Store.RotateRootAuthority(ctx, transition))
			root.UseRootKey(t, private)
			active, err := root.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.Equal(t, next.KeyID, active.KeyID)
			queued, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Queued edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential))
			grant, err := restored.AuthorizeFederationToken(ctx, relay.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, err)
			require.Equal(t, later.Translation.Authority.Epoch, grant.RelayResetEpoch)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, queued.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

// R3/A5: the ordinary enrolled connection forwards an unchanged signed key
// transition from root through a personal hub to a leaf. Old proof stays valid.
func TestRelaySignedKeyRotationPropagates(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRelayMatrixNode(t, backend, "company-member")
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.Store.CreateProject(t.Context(), "shared-project")
			require.NoError(t, err)
			root.Project = project
			_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
			original := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.Store.PinRootAuthority(t.Context(), original))
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
			issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{ProjectID: project.ID, Author: "source-agent", Title: "Keep the first key's creation proof"})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, personal)
			federationtest.SyncRelayMatrixNode(t, leaf)
			oldProof, err := root.Store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
			require.NoError(t, err)
			nextPublic, nextPrivate, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(nextPublic), PublicKey: nextPublic}
			transition, err := feddb.SignRootKeyTransition(original, next, root.Signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.Store.RotateRootAuthority(t.Context(), transition))
			root.UseRootKey(t, nextPrivate)
			comment, _, err := root.Store.CreateComment(feddb.WithRootAttribution(t.Context(), db.RootAttributionSigner{AuthorityUID: original.AuthorityUID, PrivateKey: nextPrivate}, root.Account), db.CreateCommentParams{IssueID: issue.ID, Author: "source-agent", Body: "Proof issued by the replacement key"})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, personal)
			federationtest.SyncRelayMatrixNode(t, leaf)
			for _, node := range []*federationtest.RelayMatrixNode{root, personal, leaf} {
				pin, err := node.Store.RootAuthority(t.Context(), project.UID)
				require.NoError(t, err)
				require.Equal(t, next, pin)
				history, err := node.Store.RootKeyTransitions(t.Context(), project.UID)
				require.NoError(t, err)
				require.Equal(t, []db.RootKeyTransition{transition}, history)
				proof, err := node.Store.EntityAttribution(t.Context(), project.UID, "issue", issue.UID)
				require.NoError(t, err)
				require.Equal(t, oldProof, proof)
				require.NoError(t, db.VerifyRootReceipt(original, proof))
				proof, err = node.Store.EntityAttribution(t.Context(), project.UID, "comment", comment.UID)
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
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			secondRelay := federationtest.NewRelayMatrixNode(t, backend, "second-relay")
			federationtest.EnrollRelayMatrixReplica(t, root, secondRelay, "second-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, secondRelay)
			records := collectPreparedRelayBackupRecords(t, root.Store)
			original, err := root.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			originalPrivate := root.Signer.PrivateKey
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: root.Project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			transition, err := feddb.SignRootKeyTransition(original, next, root.Signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.Store.RotateRootAuthority(ctx, transition))
			root.UseRootKey(t, private)
			federationtest.SyncRelayMatrixNode(t, relay)
			lastPublic, lastPrivate, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			last := db.RootKeyPin{ProjectUID: root.Project.UID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(lastPublic), PublicKey: lastPublic}
			secondTransition, err := feddb.SignRootKeyTransition(next, last, private)
			require.NoError(t, err)
			require.NoError(t, root.Store.RotateRootAuthority(ctx, secondTransition))
			root.UseRootKey(t, lastPrivate)
			federationtest.SyncRelayMatrixNode(t, relay)
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.UseRootKey(t, lastPrivate)
			root.Serve(t)
			second, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: relay.Project.ID, Title: "Second edit", Author: relay.Account})
			require.NoError(t, err)
			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			historyErr := errors.New("transition history unavailable")
			err = federation.SyncFederationOnce(ctx, failingTransitionHistory{Storage: relay.Store, err: historyErr}, binding, relay.Credential)
			require.ErrorIs(t, err, historyErr)
			require.ErrorContains(t, err, "root_signing_key_conflict")
			originalHandler := *root.Handler.Load()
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
				root.Handler.Store(&handler)
				err := federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
				require.ErrorContains(t, err, "root_signing_key_conflict")
				require.ErrorContains(t, err, "relay root-key offer failed")
				require.ErrorContains(t, err, "offer rejected")
				if status == http.StatusTooManyRequests {
					require.Equal(t, 2*time.Minute, retryAfterInError(err))
				}
				current, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.False(t, current.RelayConfig.UpstreamRevoked, "offer status %d", status)
				relayConfig := *current.RelayConfig
				relayConfig.UpstreamRevoked = false
				_, err = relay.Store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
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
				root.Handler.Store(&handler)
				err := federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
				require.ErrorContains(t, err, "root_signing_key_conflict")
				require.True(t, offerSeen)
				if revoked {
					require.ErrorContains(t, err, "grant revoked")
				} else {
					require.ErrorContains(t, err, "token_invalid")
					federationtest.SyncRelayMatrixNode(t, leaf)
				}
				current, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Equal(t, revoked, current.RelayConfig.UpstreamRevoked)
				relayConfig := *current.RelayConfig
				relayConfig.UpstreamRevoked = false
				_, err = relay.Store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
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
			root.Handler.Store(&postOfferHandler)
			err = federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
			require.True(t, offerAccepted)
			require.ErrorContains(t, err, "grant revoked after offer")
			current, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.True(t, current.RelayConfig.UpstreamRevoked)
			relayConfig := *current.RelayConfig
			relayConfig.UpstreamRevoked = false
			_, err = relay.Store.SetRelayBindingConfig(ctx, current.ProjectID, relayConfig)
			require.NoError(t, err)
			root.Handler.Store(&originalHandler)
			require.NoError(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential))
			federationtest.SyncRelayMatrixNode(t, secondRelay)
			_, err = restored.IssueByUID(ctx, second.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			pin, err := restored.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.Equal(t, last, pin)
			history, err := restored.RootKeyTransitions(ctx, root.Project.UID)
			require.NoError(t, err)
			require.ElementsMatch(t, []db.RootKeyTransition{transition, secondTransition}, history)

			root.UseRootKey(t, originalPrivate)
			grants, err := restored.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			var relayGrantID int64
			for _, grant := range grants {
				if grant.SpokeInstanceUID == relay.Store.InstanceUID() {
					relayGrantID = grant.ID
				}
			}
			require.NotZero(t, relayGrantID)
			authenticatedHandler := *root.Handler.Load()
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
			root.Handler.Store(&handler)
			err = federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
			require.ErrorContains(t, err, "root_signing_key_conflict")
			require.True(t, offerSeen)
			current, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.True(t, current.RelayConfig.UpstreamRevoked)
			_, err = relay.Store.AuthorizeFederationToken(ctx, leaf.Credential.Token, relay.Project.ID, "pull")
			require.Error(t, err)
		})
	}
}

func TestRelayRootKeyTransitionOfferRejectsInvalidRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			original, err := root.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			public, private, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			next := db.RootKeyPin{ProjectUID: original.ProjectUID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
			valid, err := feddb.SignRootKeyTransition(original, next, root.Signer.PrivateKey)
			require.NoError(t, err)
			otherPublic, _, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			other := db.RootKeyPin{ProjectUID: original.ProjectUID, AuthorityUID: original.AuthorityUID, KeyID: db.RootPublicKeyID(otherPublic), PublicKey: otherPublic}
			short, err := feddb.SignRootKeyTransition(original, other, root.Signer.PrivateKey)
			require.NoError(t, err)
			forged := valid
			forged.Signature = append([]byte(nil), valid.Signature...)
			forged.Signature[0] ^= 1
			root.UseRootKey(t, private)
			offer := func(upstream, downstream *federationtest.RelayMatrixNode, transition db.RootKeyTransition) {
				t.Helper()
				body, err := json.Marshal(map[string]any{"transitions": []db.RootKeyTransition{transition}})
				require.NoError(t, err)
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", upstream.HTTP.URL, upstream.Project.ID), bytes.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer "+downstream.Credential.Token)
				response, err := upstream.HTTP.Client().Do(request)
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.Equal(t, http.StatusConflict, response.StatusCode)
				pin, err := upstream.Store.RootAuthority(ctx, original.ProjectUID)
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
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.HTTP.URL, root.Project.ID), bytes.NewReader(largeBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+relay.Credential.Token)
			resp, err := root.HTTP.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusConflict, resp.StatusCode)
			for _, body := range []string{
				strings.Replace(string(raw), `"version":`, `"unknown":1,"version":`, 1),
				strings.Replace(string(raw), `"project_uid":`, `"unknown":1,"project_uid":`, 1),
			} {
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.HTTP.URL, root.Project.ID), strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+relay.Credential.Token)
				resp, err := root.HTTP.Client().Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				pin, err := root.Store.RootAuthority(ctx, root.Project.UID)
				require.NoError(t, err)
				require.Equal(t, original, pin)
			}
			grants, err := root.Store.ListFederationEnrollments(ctx)
			require.NoError(t, err)
			require.Len(t, grants, 1)
			require.NoError(t, root.Store.RevokeFederationEnrollment(ctx, grants[0].ID))
			req, err = http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/federation/relay/root-key-transitions", root.HTTP.URL, root.Project.ID), bytes.NewReader(raw))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+relay.Credential.Token)
			resp, err = root.HTTP.Client().Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			pin, err := root.Store.RootAuthority(ctx, root.Project.UID)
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
		root := federationtest.NewRecoveryRoot(t, "sqlite")
		root.HTTP = routes.replace(t, root.HTTP, "root.example.com")
		relay := federationtest.NewRelayMatrixNode(t, "sqlite", "relay-member")
		relay.HTTP = routes.replace(t, relay.HTTP, "relay.example.com")
		federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
		pin, err := root.Store.RootAuthority(t.Context(), root.Project.UID)
		require.NoError(t, err)
		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		next := db.RootKeyPin{ProjectUID: pin.ProjectUID, AuthorityUID: pin.AuthorityUID, KeyID: db.RootPublicKeyID(public), PublicKey: public}
		transition, err := feddb.SignRootKeyTransition(pin, next, root.Signer.PrivateKey)
		require.NoError(t, err)
		history := []db.RootKeyTransition{transition}
		pin = next
		t.Setenv("TEST_ROOT_OFFER_SIGNING_KEY", strings.Repeat("a", 64))
		source := signingpolicy.Source{KeyID: "root-offer", KeyEnv: "TEST_ROOT_OFFER_SIGNING_KEY", HubURL: root.HTTP.URL}
		enrollment, err := root.Store.AuthorizeFederationToken(t.Context(), relay.Credential.Token, root.Project.ID, "push")
		require.NoError(t, err)
		state := filepath.Join(t.TempDir(), "replay.state")
		require.NoError(t, federationsigning.InitializeReplayState(state))
		verifier, err := federationsigning.NewVerifier(root.HTTP.URL, []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.ID}}, state)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, verifier.Close()) })
		root.Signer.PrivateKey = private
		server := daemon.NewServer(httpd.Config{DB: root.Store, FederationCredentials: root.Credentials, RootSigning: httpd.NewRootSigning(root.Signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, FederationSigning: verifier, FederationSigningRequired: true})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		handler := server.Handler()
		root.Handler.Store(&handler)
		client, err := federation.NewClient(t.Context(), root.HTTP.URL, relay.Credential.Token, clientpkg.Opts{FederationSigning: &source})
		require.NoError(t, err)
		time.Sleep(federationsigning.Quarantine)
		require.NoError(t, client.OfferRootKeyTransitions(t.Context(), root.Project.ID, history))
		recovered, err := root.Store.RootAuthority(t.Context(), root.Project.UID)
		require.NoError(t, err)
		require.Equal(t, pin, recovered)
	})
}
