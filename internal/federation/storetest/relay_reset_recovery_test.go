package storetest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"maps"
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

func relayResetRecoveryRoot(t *testing.T, backend string) (*federationtest.RelayMatrixNode, *federationtest.RelayMatrixNode) {
	t.Helper()
	root := federationtest.NewRelayMatrixNode(t, backend, "root-member")
	replica := federationtest.NewRelayMatrixNode(t, backend, "replica-member")
	project, err := root.Store.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	return root, replica
}

// R4/A6: work arriving after the drain must block checkpoint installation.
// A retry delivers that same source event before replacing the projection.
func TestRelayResetPreservesIntentArrivingAfterDrain(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, boundary := range []string{"before_capture", "after_capture", "lost_reply", "lost_activation"} {
			t.Run(backend+"/"+boundary, func(t *testing.T) {
				root, replica := relayResetRecoveryRoot(t, backend)
				ctx := t.Context()
				_, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "source-agent", Title: "Compacted original"})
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
				upstream := root.HTTP
				var local db.Issue
				var source db.Event
				var lateRoot db.Issue
				var lateRootSource db.Event
				var lateRootErr error
				rootArrived := false
				var creationErr error
				injected := false
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("epoch") == "2" && !rootArrived {
						rootArrived = true
						lateRoot, lateRootSource, lateRootErr = root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "source-agent", Title: "Root write after checkpoint capture"})
						if boundary == "lost_activation" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
					}
					if !strings.HasSuffix(r.URL.Path, "/federation/relay/reset") || injected {
						upstream.Config.Handler.ServeHTTP(w, r)
						return
					}
					captured := httptest.NewRecorder()
					if boundary != "before_capture" {
						upstream.Config.Handler.ServeHTTP(captured, r)
					}
					injected = true
					local, source, creationErr = replica.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.Project.ID, Author: "offline-agent", Title: "Intent arriving during checkpoint fetch"})
					if boundary == "before_capture" {
						upstream.Config.Handler.ServeHTTP(captured, r)
					}
					if boundary == "lost_reply" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					maps.Copy(w.Header(), captured.Header())
					w.WriteHeader(captured.Code)
					_, _ = w.Write(captured.Body.Bytes())
				}))
				t.Cleanup(proxy.Close)
				root.HTTP = proxy
				federationtest.EnrollRelayMatrixReplica(t, root, replica, "replica-project", false)
				binding, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
				require.NoError(t, err)
				err = federation.SyncFederationOnce(ctx, replica.Store, binding, replica.Credential)
				if boundary == "lost_reply" {
					require.Error(t, err)
				} else {
					require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
				}
				require.True(t, injected)
				require.NoError(t, creationErr)
				retained, err := replica.Store.IssueByUID(ctx, local.UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Equal(t, local.Title, retained.Title)
				unchanged, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
				require.NoError(t, err)
				require.Equal(t, binding.RelayConfig.ResetEpoch, unchanged.RelayConfig.ResetEpoch)
				if boundary == "lost_activation" {
					current, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
					require.NoError(t, err)
					require.Error(t, federation.SyncFederationOnce(ctx, replica.Store, current, replica.Credential))
					installed, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
					require.NoError(t, err)
					require.Equal(t, int64(2), installed.RelayConfig.ResetEpoch, "projection committed before the activation request failed")
				}
				federationtest.SyncRelayMatrixNode(t, replica)
				require.True(t, rootArrived)
				require.NoError(t, lateRootErr)
				for _, node := range []*federationtest.RelayMatrixNode{root, replica} {
					proof, err := node.Store.EntityAttribution(ctx, root.Project.UID, "issue", local.UID)
					require.NoError(t, err)
					require.Equal(t, source.UID, proof.EventUID)
					require.Equal(t, source.ContentHash, proof.ContentHash)
					newProof, err := node.Store.EntityAttribution(ctx, root.Project.UID, "issue", lateRoot.UID)
					require.NoError(t, err)
					require.Equal(t, lateRootSource.UID, newProof.EventUID)
					require.Equal(t, lateRootSource.ContentHash, newProof.ContentHash)

				}
			})
		}
	}
}

// R4/A6: signaled recovery drains existing old-epoch work before switching the
// namespace, including fresh offline intent and deliveries owed by the root.
func TestRelayResetDrainsPending(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, replica := relayResetRecoveryRoot(t, backend)
			ctx := t.Context()
			original, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "source-agent", Title: "Compacted original"})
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
			federationtest.EnrollRelayMatrixReplica(t, root, replica, "replica-project", false)
			local, _, err := replica.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.Project.ID, Author: "offline-agent", Title: "Offline work before first sync"})
			require.NoError(t, err)
			inbound, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "root-agent", Title: "Delivery owed before reset"})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, replica)
			for _, uid := range []string{original.UID, local.UID, inbound.UID} {
				_, err = root.Store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
				require.NoError(t, err)
				got, err := replica.Store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Equal(t, "verified", got.Verification)
			}
			binding, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
			require.NoError(t, err)
			require.Greater(t, binding.RelayConfig.ResetEpoch, int64(1))
			federationtest.SyncRelayMatrixNode(t, replica)
		})
	}
}

// R4: a second purge after an installed checkpoint must advertise and install
// another signed current state rather than silently keeping the removed row.
func TestRelayRepeatedPurgeReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, replica := relayResetRecoveryRoot(t, backend)
			ctx := t.Context()
			var issues []db.Issue
			for _, title := range []string{"First purge", "Second purge", "Retained content"} {
				issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{ProjectID: root.Project.ID, Author: "source-agent", Title: title})
				require.NoError(t, err)
				issues = append(issues, issue)
			}
			federationtest.EnrollRelayMatrixReplica(t, root, replica, "replica-project", false)
			federationtest.SyncRelayMatrixNode(t, replica)
			epoch := int64(1)
			for _, issue := range issues[:2] {
				_, err := root.Store.PurgeIssue(ctx, issue.ID, "admin", nil)
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, replica)
				_, err = replica.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
				binding, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
				require.NoError(t, err)
				require.Greater(t, binding.RelayConfig.ResetEpoch, epoch)
				epoch = binding.RelayConfig.ResetEpoch
				retained, err := replica.Store.IssueByUID(ctx, issues[2].UID, db.IncludeDeletedYes)
				require.NoError(t, err)
				require.Equal(t, "verified", retained.Verification)
				federationtest.SyncRelayMatrixNode(t, replica)
			}
		})
	}
}

// A6: restoring an archived replica preserves and drains its retained local
// intent. Archive/restore must not require deleting an outbox or credential.
func TestRelayArchivedPendingRecovery(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root, replica := relayResetRecoveryRoot(t, backend)
			ctx := t.Context()
			federationtest.EnrollRelayMatrixReplica(t, root, replica, "replica-project", false)
			federationtest.SyncRelayMatrixNode(t, replica)
			issue, source, err := replica.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.Project.ID, Author: "offline-agent", Title: "Retained before archive"})
			require.NoError(t, err)
			binding, err := replica.Store.FederationBindingByProject(ctx, replica.Project.ID)
			require.NoError(t, err)
			before, err := replica.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 32)
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.Equal(t, source.UID, before[0].SourceUID)
			_, _, err = replica.Store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: replica.Project.ID, Actor: replica.Account, Force: true})
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
			blocked, err := replica.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 32)
			require.NoError(t, err)
			require.Equal(t, before, blocked, "blocked archive preserves the emitted local intent")
			federationtest.SyncRelayMatrixNode(t, replica)
			_, archived, err := replica.Store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: replica.Project.ID, Actor: replica.Account, Force: true})
			require.NoError(t, err)
			require.NotNil(t, archived)
			_, _, changed, err := replica.Store.RestoreProject(ctx, replica.Project.ID, replica.Account)
			require.NoError(t, err)
			require.True(t, changed)
			after, err := replica.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 32)
			require.NoError(t, err)
			require.NotEmpty(t, after)
			require.Equal(t, archived.UID, after[0].SourceUID, "restore retains the archive delivery rather than discarding it")
			require.Equal(t, archived.ContentHash, after[0].SourceHash)
			federationtest.SyncRelayMatrixNode(t, replica)
			for _, node := range []*federationtest.RelayMatrixNode{root, replica} {
				project, err := node.Store.ProjectByUID(ctx, issue.ProjectUID)
				require.NoError(t, err)
				require.Nil(t, project.DeletedAt, "another instance's lifecycle audit does not archive this catalog")
				got, err := node.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, "verified", got.Verification)
				require.Equal(t, root.Account, got.AccountableActor)
				require.Equal(t, "offline-agent", got.SourceActor)
			}
			pending, err := replica.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 32)
			require.NoError(t, err)
			require.Empty(t, pending)
			federationtest.SyncRelayMatrixNode(t, replica)
			retained, err := root.Store.EventsByUIDs(ctx, root.Project.ID, []string{source.UID})
			require.NoError(t, err)
			require.Len(t, retained, 1)
			require.Equal(t, source.ContentHash, retained[0].ContentHash)
		})
	}
}
