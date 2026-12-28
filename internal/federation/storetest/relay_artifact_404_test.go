package storetest

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

const (
	artifact404ProxyNormal int32 = iota
	artifact404ProxyPull
	artifact404ProxyEvents
	artifact404ProxyPush
)

func TestRelayArtifactOnly404KeepsDescendants(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root, relay, leaf, pin := relayResetHierarchy(t, backend)
			var mode atomic.Int32
			var pushRejected atomic.Bool
			handler := *root.Handler.Load()
			var proxy http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode.Load() == artifact404ProxyEvents && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("stream") == db.RelayStreamEvent {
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
				if mode.Load() == artifact404ProxyPull && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("stream") == db.RelayStreamArtifact {
					http.NotFound(w, r)
					return
				}
				handler.ServeHTTP(w, r)
			})
			root.Handler.Store(&proxy)
			var issue db.Issue
			require.True(t, t.Run("pull_404", func(t *testing.T) {
				mode.Store(artifact404ProxyPull)
				for i := range 3 {
					issue = createRootIssue(t, root, fmt.Sprintf("Issue %d", i))
					binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
					require.NoError(t, err)
					err = federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential)
					require.Error(t, err)
					binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
					require.NoError(t, err)
					require.False(t, binding.RelayConfig.UpstreamRevoked)
					status, err := relay.Store.FederationSyncStatusByProject(ctx, relay.Project.ID)
					require.NoError(t, err)
					require.NotNil(t, status.LastError)
					require.Contains(t, *status.LastError, "relay artifact exchange failed")
					federationtest.SyncRelayMatrixNode(t, leaf)
					requireRootIssueSet(t, leaf, root.Project.UID, pin, []db.Issue{issue}, nil)
				}
			}))
			mode.Store(artifact404ProxyNormal)
			federationtest.SyncRelayMatrixNode(t, relay)
			require.True(t, t.Run("push_404", func(t *testing.T) {
				purged := createRootIssue(t, root, "Purged issue")
				federationtest.SyncRelayMatrixNode(t, relay)
				_, err := root.Store.PurgeIssue(ctx, purged.ID, "admin", nil)
				require.NoError(t, err)
				durable, err := relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, relayBackupArtifact(t, relay, issue))
				require.NoError(t, err)
				require.True(t, durable)
				mode.Store(artifact404ProxyPush)
				binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Error(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential))
				require.True(t, pushRejected.Load())
				binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.False(t, binding.RelayConfig.UpstreamRevoked)
				_, err = relay.Store.AuthorizeFederationToken(ctx, leaf.Credential.Token, relay.Project.ID, "pull")
				require.NoError(t, err)
			}))
			mode.Store(artifact404ProxyNormal)
			federationtest.SyncRelayMatrixNode(t, relay)
			mode.Store(artifact404ProxyEvents)
			require.True(t, t.Run("grant_refused", func(t *testing.T) {
				binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.Error(t, federation.SyncFederationOnce(ctx, relay.Store, binding, relay.Credential))
				binding, err = relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.True(t, binding.RelayConfig.UpstreamRevoked)
				_, err = relay.Store.AuthorizeFederationToken(ctx, leaf.Credential.Token, relay.Project.ID, "pull")
				require.Error(t, err)
			}))
		})
	}
}
