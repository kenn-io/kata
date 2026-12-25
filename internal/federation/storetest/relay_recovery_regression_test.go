package storetest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelayMembershipRegrantCatchup(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRecoveryRoot(t, backend)
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			team, _, err := root.Store.CreateTeam(t.Context(), "shared-team", "admin")
			require.NoError(t, err)
			_, err = root.Store.SetTeamMembership(t.Context(), team.UID, root.Account, true, "admin")
			require.NoError(t, err)
			_, _, err = root.Store.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: root.Project.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "admin")
			require.NoError(t, err)
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
			federationtest.SyncRelayMatrixNode(t, personal)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = root.Store.SetTeamMembership(t.Context(), team.UID, root.Account, false, "admin")
			require.NoError(t, err)
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), personal.Store, binding, personal.Credential))
			binding, err = personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.True(t, binding.RelayConfig.UpstreamRevoked)
			leafBinding, err := leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(t.Context(), leaf.Store, leafBinding, leaf.Credential))
			leafBinding, err = leaf.Store.FederationBindingByProject(t.Context(), leaf.Project.ID)
			require.NoError(t, err)
			require.True(t, leafBinding.RelayConfig.UpstreamRevoked)
			_, err = root.Store.SetTeamMembership(t.Context(), team.UID, root.Account, true, "admin")
			require.NoError(t, err)
			_, err = root.Store.AuthorizeFederationToken(t.Context(), personal.Credential.Token, root.Project.ID, "pull")
			require.NoError(t, err, "the original credential is live again on the root")
			oldPin, err := root.Store.RootAuthority(t.Context(), root.Project.UID)
			require.NoError(t, err)
			nextPublic, nextPrivate, err := ed25519.GenerateKey(nil)
			require.NoError(t, err)
			nextPin := db.RootKeyPin{
				ProjectUID: root.Project.UID, AuthorityUID: oldPin.AuthorityUID,
				KeyID: db.RootPublicKeyID(nextPublic), PublicKey: nextPublic,
			}
			transition, err := feddb.SignRootKeyTransition(oldPin, nextPin, root.Signer.PrivateKey)
			require.NoError(t, err)
			require.NoError(t, root.Store.RotateRootAuthority(t.Context(), transition))
			root.UseRootKey(t, nextPrivate)
			personalIssue, _, err := personal.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: personal.Project.ID, Title: "Offline task", Author: personal.Account})
			require.NoError(t, err)
			err = federation.SyncFederationOnce(t.Context(), personal.Store, binding, personal.Credential)
			require.NoError(t, err, "A4: restored membership must permit ordinary catchup with the current credential")
			leafIssue, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Title: "Queued leaf task", Author: leaf.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, personal)
			federationtest.SyncRelayMatrixNode(t, leaf)
			for _, node := range []*federationtest.RelayMatrixNode{root, personal, leaf} {
				for _, uid := range []string{personalIssue.UID, leafIssue.UID} {
					restored, err := node.Store.IssueByUID(t.Context(), uid, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, root.Account, restored.AccountableActor)
				}
				current, err := node.Store.FederationBindingByProject(t.Context(), node.Project.ID)
				require.NoError(t, err)
				if node != root {
					require.False(t, current.RelayConfig.UpstreamRevoked)
				}
			}
		})
	}
}

// A4: a successful handshake cannot overwrite a concurrent operator decision.
type relayRecoveryChangedStore struct {
	db.Storage
	beforeRecovery func()
}

func (s relayRecoveryChangedStore) SetRelayBindingConfig(ctx context.Context, id int64, config db.RelayBindingConfig, expected ...db.RelayBindingConfig) (db.FederationBinding, error) {
	if len(expected) == 1 {
		s.beforeRecovery()
	}
	return s.Storage.SetRelayBindingConfig(ctx, id, config, expected...)
}
func TestRelayRegrantPreservesConcurrentConfiguration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRecoveryRoot(t, backend)
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			binding, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			revoked := *binding.RelayConfig
			revoked.UpstreamRevoked = true
			binding, err = personal.Store.SetRelayBindingConfig(t.Context(), personal.Project.ID, revoked)
			require.NoError(t, err)
			changed := revoked
			changed.ServeDownstream = false
			wrapped := relayRecoveryChangedStore{Storage: personal.Store, beforeRecovery: func() {
				_, err := personal.Store.SetRelayBindingConfig(t.Context(), personal.Project.ID, changed)
				require.NoError(t, err)
			}}
			err = federation.SyncFederationOnce(t.Context(), wrapped, binding, personal.Credential)
			require.ErrorIs(t, err, db.ErrRemoteEventConflict)
			current, err := personal.Store.FederationBindingByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.Equal(t, changed, *current.RelayConfig)
		})
	}
}

// A4/A6: regranted authority must compose with old-epoch drain, lost
// activation and the deliberate no-reset-with-active-descendants boundary.
func TestRelayRegrantResetRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, boundary := range []string{"drain", "lost_activation", "activation_unreached", "pending_descendant"} {
			t.Run(backend+"/"+boundary, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
				team, _, err := root.Store.CreateTeam(ctx, "shared-team", "admin")
				require.NoError(t, err)
				_, err = root.Store.SetTeamMembership(ctx, team.UID, root.Account, true, "admin")
				require.NoError(t, err)
				_, _, err = root.Store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: root.Project.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "admin")
				require.NoError(t, err)
				original, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Compacted original", Author: "source-agent"})
				require.NoError(t, err)
				executor := root.Store.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				query := "DELETE FROM events WHERE project_id=?"
				if backend == "postgres" {
					query = "DELETE FROM events WHERE project_id=$1"
				}
				_, err = executor.ExecContext(ctx, query, root.Project.ID)
				require.NoError(t, err)
				activated := false
				if boundary == "lost_activation" || boundary == "activation_unreached" {
					upstream := root.HTTP
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("epoch") == "2" && !activated {
							activated = true
							if boundary == "lost_activation" {
								upstream.Config.Handler.ServeHTTP(httptest.NewRecorder(), r)
							}
							w.WriteHeader(http.StatusServiceUnavailable) // Activation committed; its response is lost.
							return
						}
						upstream.Config.Handler.ServeHTTP(w, r)
					}))
					t.Cleanup(proxy.Close)
					root.HTTP = proxy
				}
				federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", boundary == "pending_descendant")
				var leaf *federationtest.RelayMatrixNode
				if boundary == "pending_descendant" {
					leaf = federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
					federationtest.EnrollRelayMatrixReplica(t, personal, leaf, "leaf-alias", false)
				}
				_, err = root.Store.SetTeamMembership(ctx, team.UID, root.Account, false, "admin")
				require.NoError(t, err)
				binding, err := personal.Store.FederationBindingByProject(ctx, personal.Project.ID)
				require.NoError(t, err)
				require.Error(t, federation.SyncFederationOnce(ctx, personal.Store, binding, personal.Credential))
				binding, err = personal.Store.FederationBindingByProject(ctx, personal.Project.ID)
				require.NoError(t, err)
				require.True(t, binding.RelayConfig.UpstreamRevoked)
				if leaf != nil {
					_, err = personal.Store.AuthorizeFederationToken(ctx, leaf.Credential.Token, personal.Project.ID, "pull")
					require.Error(t, err, "observed upstream revocation denies descendants")
				}
				_, err = root.Store.SetTeamMembership(ctx, team.UID, root.Account, true, "admin")
				require.NoError(t, err)
				local, source, err := personal.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: personal.Project.ID, Title: "Queued while revoked", Author: personal.Account})
				require.NoError(t, err)
				err = federation.SyncFederationOnce(ctx, personal.Store, binding, personal.Credential)
				if boundary == "drain" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				current, readErr := personal.Store.FederationBindingByProject(ctx, personal.Project.ID)
				require.NoError(t, readErr)
				require.False(t, current.RelayConfig.UpstreamRevoked, "only the validated live regrant clears admission")
				got, readErr := root.Store.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
				require.NoError(t, readErr, "old-epoch intent drains before reset")
				require.Equal(t, root.Account, got.AccountableActor)
				proof, readErr := root.Store.EntityAttribution(ctx, root.Project.UID, "issue", local.UID)
				require.NoError(t, readErr)
				require.Equal(t, source.UID, proof.EventUID)
				require.Equal(t, source.ContentHash, proof.ContentHash)
				if leaf != nil {
					require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush, "delivery owed to the descendant blocks installation before the enrollment guard")
					require.Equal(t, binding.RelayConfig.ResetEpoch, current.RelayConfig.ResetEpoch, "failed installation keeps the consistent old namespace")
					_, readErr = personal.Store.AuthorizeFederationToken(ctx, leaf.Credential.Token, personal.Project.ID, "pull")
					require.NoError(t, readErr, "current authenticated root authority admits existing descendants even when safe reset is blocked")
					retained, readErr := personal.Store.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
					require.NoError(t, readErr)
					require.Equal(t, local.UID, retained.UID)
					return
				}
				if boundary == "lost_activation" || boundary == "activation_unreached" {
					require.True(t, activated)
					require.Equal(t, int64(2), current.RelayConfig.ResetEpoch)
					grant, readErr := root.Store.AuthorizeFederationToken(ctx, personal.Credential.Token, root.Project.ID, "pull")
					require.NoError(t, readErr)
					if boundary == "lost_activation" {
						require.Equal(t, current.RelayConfig.ResetEpoch, grant.RelayResetEpoch)
					} else {
						require.Equal(t, binding.RelayConfig.ResetEpoch, grant.RelayResetEpoch, "upstream remains in the old namespace until activation arrives")
					}
					federationtest.SyncRelayMatrixNode(t, personal)
				}
				_, err = personal.Store.IssueByUID(ctx, original.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				retained, err := personal.Store.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, source.UID, proof.EventUID)
				require.Equal(t, root.Account, retained.AccountableActor)
			})
		}
	}
}
