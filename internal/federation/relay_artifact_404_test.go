package federation_test

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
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
			require.NoError(t, root.store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
			var mode atomic.Int32
			handler := root.http.Config.Handler
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode.Load() == 3 {
					http.NotFound(w, r)
					return
				}
				if mode.Load() != 0 && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("stream") == db.RelayStreamArtifact {
					if mode.Load() == 2 {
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
			mode.Store(1)
			for i := range 3 {
				issue, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Issue %d", i), Author: root.account})
				require.NoError(t, err)
				binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				err = federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential)
				require.Error(t, err)
				binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.False(t, binding.RelayConfig.UpstreamRevoked)
				status, err := relay.store.FederationSyncStatusByProject(ctx, relay.project.ID)
				require.NoError(t, err)
				require.NotNil(t, status.LastError)
				require.Contains(t, *status.LastError, "relay artifact exchange failed")
				_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
				require.NoError(t, err)
				syncRelayMatrixNode(t, leaf)
				_, err = leaf.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			mode.Store(0)
			syncRelayMatrixNode(t, relay)
			mode.Store(2)
			binding, err := relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRevoked)
			_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
			require.Error(t, err)
			mode.Store(0)
			syncRelayMatrixNode(t, relay)
			mode.Store(3)
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(ctx, relay.store, binding, relay.credential))
			binding, err = relay.store.FederationBindingByProject(ctx, relay.project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRevoked)
			_, err = relay.store.AuthorizeFederationToken(ctx, leaf.credential.Token, relay.project.ID, "pull")
			require.Error(t, err)
		})
	}
}
