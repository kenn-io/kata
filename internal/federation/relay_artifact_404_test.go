package federation_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/federation"
)

const (
	artifact404ProxyNormal int32 = iota
	artifact404ProxyPull
	artifact404ProxyCodedPull
	artifact404ProxyAll
	artifact404ProxyPush
)

func TestRelayArtifactOnly404KeepsDescendants(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := newRelayMatrixNode(t, backend, "root-member")
			relay := newRelayMatrixNode(t, backend, "relay-member")
			leaf := newRelayMatrixNode(t, backend, "leaf-member")
			project, err := root.store.CreateProject(ctx, "shared-project")
			require.NoError(t, err)
			root.project = project
			_, err = root.store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
			require.NoError(t, err)
			public := root.signer.PrivateKey.Public().(ed25519.PublicKey)
			pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
			require.NoError(t, root.store.PinRootAuthority(ctx, pin))
			var mode atomic.Int32
			var pushRejected atomic.Bool
			handler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode.Load() == artifact404ProxyAll {
					http.NotFound(w, r)
					return
				}
				if mode.Load() == artifact404ProxyPush && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/relay:accept") {
					raw, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var batch db.RelayBatch
					_ = json.Unmarshal(decodeArtifactWire(t, raw, r.Header.Get("Content-Encoding")), &batch)
					if batch.Stream == db.RelayStreamArtifact {
						pushRejected.Store(true)
						http.NotFound(w, r)
						return
					}
				}
				if (mode.Load() == artifact404ProxyPull || mode.Load() == artifact404ProxyCodedPull) && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("stream") == db.RelayStreamArtifact {
					if mode.Load() == artifact404ProxyCodedPull {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"not found"}}`))
					} else {
						http.NotFound(w, r)
					}
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			root.http = proxy
			enrollRelayMatrixReplica(t, root, relay, "relay-alias", true)
			enrollRelayMatrixReplica(t, relay, leaf, "leaf-alias", false)
			syncRelayMatrixNode(t, relay)
			syncRelayMatrixNode(t, leaf)
			var issueUID string
			checkPull := func(t *testing.T) {
				t.Helper()
				for i := range 3 {
					issue, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Issue %d", i), Author: root.account})
					require.NoError(t, err)
					issueUID = issue.UID
					binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
					require.Error(t, err)
					binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
					require.NoError(t, err)
					require.False(t, binding.RelayConfig.UpstreamRevoked)
					code, raw := relayMatrixRequest(t, relay, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation/status", relay.project.ID), "bootstrap-test-token", nil)
					require.Equal(t, http.StatusOK, code, string(raw))
					var status api.FederationStatusBody
					require.NoError(t, json.Unmarshal(raw, &status))
					require.Len(t, status.Statuses, 1)
					require.NotNil(t, status.Statuses[0].LastError)
					require.Contains(t, *status.Statuses[0].LastError, "relay artifact exchange failed")
					_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
					require.NoError(t, err)
					syncRelayMatrixNode(t, leaf)
					_, err = leaf.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					proof, err := leaf.store.EntityAttribution(ctx, project.UID, "issue", issue.UID)
					require.NoError(t, err)
					require.NoError(t, db.VerifyRootReceipt(pin, proof))
				}
			}
			for _, tc := range []struct {
				name string
				mode int32
			}{{"pull_404", artifact404ProxyPull}, {"coded_not_found_404", artifact404ProxyCodedPull}} {
				mode.Store(tc.mode)
				require.True(t, t.Run(tc.name, checkPull))
				mode.Store(artifact404ProxyNormal)
				syncRelayMatrixNode(t, relay)
			}
			require.True(t, t.Run("push_404", func(t *testing.T) {
				issue, err := relay.store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
				identity := embedding.ArtifactIdentity{ProjectUID: project.UID, IssueUID: issue.UID, ProducerInstanceUID: relay.store.InstanceUID(), Provider: "openai-compatible", Model: "example-model", Dimensions: 2, InputType: "none", Normalization: "none", Preprocessing: "kata.issue/v2", RecipeVersion: 2, SplitMaxRunes: 2000, SplitOverlap: 200, RecipeFingerprint: strings.Repeat("a", 64)}
				artifact, err := embedding.NewArtifact(identity, embedding.EmbedText(issue.Title, issue.Body), [][]float32{{1, 0}})
				require.NoError(t, err)
				durable, err := relay.store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
				require.NoError(t, err)
				require.True(t, durable)
				mode.Store(artifact404ProxyPush)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				pending, err := relay.store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 32)
				require.NoError(t, err)
				require.NotEmpty(t, pending)
				require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
				require.True(t, pushRejected.Load())
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.False(t, binding.RelayConfig.UpstreamRevoked)
				_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
				require.NoError(t, err)
			}))
			mode.Store(artifact404ProxyNormal)
			syncRelayMatrixNode(t, relay)
			mode.Store(artifact404ProxyAll)
			require.True(t, t.Run("grant_refused", func(t *testing.T) {
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.True(t, binding.RelayConfig.UpstreamRevoked)
				_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
				require.Error(t, err)
			}))
		})
	}
}
