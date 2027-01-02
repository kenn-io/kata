package storetest

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

func TestRelaySpokeBackupRestoreCatchesUpAndContinuesSyncing(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, withPostRestoreEdit := range []bool{false, true} {
			name := backend + "/idle_spoke"
			if withPostRestoreEdit {
				name = backend + "/with_post_restore_local_edit"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				initial, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "Initial task",
					Author:    root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				// Back up the spoke while it only knows about initial.
				spokeBackup := collectPreparedRelayBackupRecords(t, spoke.Store)

				// Advance both hub and spoke past the spoke's backup point.
				missedHub, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "Missed hub task",
					Author:    root.Account,
				})
				require.NoError(t, err)
				missedSpoke, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: spoke.Project.ID,
					Title:     "Pre-restore spoke task",
					Author:    spoke.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)
				_, err = root.Store.IssueByUID(ctx, missedSpoke.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				// Restore the spoke from its earlier backup.
				restoredSpoke := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredSpoke.ImportReplay(ctx, spokeBackup, db.ImportOptions{}))
				spoke.Store = restoredSpoke
				spoke.Serve(t)

				var postRestoreLocal db.Issue
				if withPostRestoreEdit {
					postRestoreLocal, _, err = spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: spoke.Project.ID,
						Title:     "Post-restore local task",
						Author:    spoke.Account,
					})
					require.NoError(t, err)
				}

				// Sync should catch up missed work and preserve any post-restore local edits.
				federationtest.SyncRelayMatrixNode(t, spoke)
				federationtest.SyncRelayMatrixNode(t, spoke)

				for _, want := range []db.Issue{initial, missedHub, missedSpoke} {
					got, err := spoke.Store.IssueByUID(ctx, want.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, want.Title, got.Title)
				}
				if withPostRestoreEdit {
					got, err := root.Store.IssueByUID(ctx, postRestoreLocal.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, postRestoreLocal.Title, got.Title)
				}

				// Verify ongoing bidirectional sync after recovery.
				afterSpoke, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: spoke.Project.ID,
					Title:     "After recovery spoke task",
					Author:    spoke.Account,
				})
				require.NoError(t, err)
				afterHub, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "After recovery hub task",
					Author:    root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				_, err = root.Store.IssueByUID(ctx, afterSpoke.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = spoke.Store.IssueByUID(ctx, afterHub.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				// A subsequent hub purge must succeed cleanly (retired old-epoch outbox rows),
				// and taking a fresh backup of the recovered spoke must pass export validation.
				_ = collectPreparedRelayBackupRecords(t, spoke.Store)
				_, err = root.Store.PurgeIssue(rootCtx, afterHub.ID, root.Account, new("post-catchup purge"))
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)
				_, err = spoke.Store.IssueByUID(ctx, afterHub.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)

				quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.Empty(t, quarantines)
			})
		}
	}
}

func TestRelaySpokeEarlierEpochBackupAndIntermediateRelayCatchUp(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend+"/earlier_epoch_with_local_edit", func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			// Back up spoke at epoch 1.
			spokeBackup := collectPreparedRelayBackupRecords(t, spoke.Store)

			// Advance hub to epoch 2 via a purge.
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Epoch 1 purged task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			_, err = root.Store.PurgeIssue(rootCtx, toPurge.ID, root.Account, new("epoch 2 purge"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Restore spoke from its epoch 1 backup and create a post-restore local task.
			// First also sync a spoke-created task in epoch 2 before restoring so
			// recovery must catch up post-checkpoint epoch-2 work despite the hub's
			// epoch-2 acknowledged cursor.
			epoch2Synced, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Epoch 2 synced spoke task", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			restoredSpoke := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredSpoke.ImportReplay(ctx, spokeBackup, db.ImportOptions{}))
			spoke.Store = restoredSpoke
			spoke.Serve(t)

			localAfter, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Local task on epoch 1 backup", Author: spoke.Account,
			})
			require.NoError(t, err)

			federationtest.SyncRelayMatrixNode(t, spoke)
			federationtest.SyncRelayMatrixNode(t, spoke)

			got, err := root.Store.IssueByUID(ctx, localAfter.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, localAfter.Title, got.Title)
			gotEpoch2, err := spoke.Store.IssueByUID(ctx, epoch2Synced.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "earlier-epoch restore must catch up work synced in epoch 2")
			require.Equal(t, epoch2Synced.Title, gotEpoch2.Title)
			_, err = spoke.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})

		t.Run(backend+"/intermediate_relay_leaf_catchup", func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			leafBackup := collectPreparedRelayBackupRecords(t, leaf.Store)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			newer, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Work past leaf backup", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Restore leaf behind intermediate relay (which has no prior root checkpoint yet).
			restoredLeaf := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredLeaf.ImportReplay(ctx, leafBackup, db.ImportOptions{}))
			leaf.Store = restoredLeaf
			leaf.Serve(t)

			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, leaf)

			got, err := leaf.Store.IssueByUID(ctx, newer.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, newer.Title, got.Title)
		})
	}
}

func TestRelayHubBackupRestoreConvergesRootAuthoredEdits(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, withNewHubEdit := range []bool{false, true} {
			name := backend + "/quiet_restore_and_purge"
			if withNewHubEdit {
				name = backend + "/restore_with_new_root_edit"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				kept, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "Kept open task",
					Author:    root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				// Back up the hub while kept is open.
				hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

				// Make root-authored changes after the backup and sync them to spoke.
				_, _, _, err = root.Store.CloseIssue(rootCtx, kept.ID, "done", "Closed after backup", root.Account, nil)
				require.NoError(t, err)
				rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "Task created after backup",
					Author:    root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				spokeKept, err := spoke.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, "closed", spokeKept.Status)
				_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedNo)
				require.NoError(t, err)

				// Restore hub to the backup where kept was still open and rolledBack did not exist.
				restoredRoot := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
				root.Store = restoredRoot
				root.Serve(t)

				var replacement db.Issue
				if withNewHubEdit {
					replacement, _, err = root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
						ProjectID: root.Project.ID,
						Title:     "Replacement task after restore",
						Author:    root.Account,
					})
					require.NoError(t, err)
				}

				// Two sync passes converge both quiet restores and receipt-collision restores.
				federationtest.SyncRelayMatrixNode(t, spoke)
				federationtest.SyncRelayMatrixNode(t, spoke)

				spokeKept, err = spoke.Store.IssueByUID(ctx, kept.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, "open", spokeKept.Status)
				_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
				if withNewHubEdit {
					got, err := spoke.Store.IssueByUID(ctx, replacement.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.Equal(t, replacement.Title, got.Title)
				}

				// A subsequent purge on the hub must install cleanly without receipt deadlock.
				toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     "Later purged task",
					Author:    root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)
				_, err = root.Store.PurgeIssue(rootCtx, toPurge.ID, root.Account, nil)
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				_, err = spoke.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
				quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.Empty(t, quarantines)
			})
		}
	}
}

func TestRelayHubBackupRestoreAcrossEpochConvergesRootRollback(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			baseline, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Before backup", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Back up root at epoch 1.
			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Create a root-authored task, then advance both peers to epoch 2 via an unrelated purge.
			rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Created after backup before epoch 2", Author: root.Account,
			})
			require.NoError(t, err)
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purged to advance epoch", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			_, err = root.Store.PurgeIssue(rootCtx, toPurge.ID, root.Account, new("advance to epoch 2"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore root from epoch-1 backup (rolledBack no longer exists on root).
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			// Syncing reconciles spoke back to the restored root state without stranding rolledBack.
			federationtest.SyncRelayMatrixNode(t, spoke)
			federationtest.SyncRelayMatrixNode(t, spoke)

			_, err = spoke.Store.IssueByUID(ctx, baseline.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelaySpokeRestoreDoesNotResurrectPurgedTask(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Create a spoke task, back up the spoke BEFORE pushing it, then push and purge it at root.
			purgedLocal, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Will be purged after push", Author: spoke.Account,
			})
			require.NoError(t, err)
			spokeBackup := collectPreparedRelayBackupRecords(t, spoke.Store)

			federationtest.SyncRelayMatrixNode(t, spoke)
			rootCopy, err := root.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			_, err = root.Store.PurgeIssue(rootCtx, rootCopy.ID, root.Account, new("purge synced task"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Restore spoke from pre-push backup: recovery must see the root receipt in
			// the checkpoint and NOT resurrect the purged task.
			restoredSpoke := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredSpoke.ImportReplay(ctx, spokeBackup, db.ImportOptions{}))
			spoke.Store = restoredSpoke
			spoke.Serve(t)

			federationtest.SyncRelayMatrixNode(t, spoke)
			federationtest.SyncRelayMatrixNode(t, spoke)

			_, err = root.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "restored spoke must not resurrect purged task on root")
			_, err = spoke.Store.IssueByUID(ctx, purgedLocal.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "restored spoke must not resurrect purged task locally")
		})
	}
}

func TestRelayHubRollbackMultiSpokeAndIntermediateRelayForward(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke1 := federationtest.NewRelayMatrixNode(t, backend, "spoke1-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke1, "spoke1-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, spoke1)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Root task lost on restore", Author: root.Account,
			})
			require.NoError(t, err)
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purged to advance epoch across multiple spokes", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke1)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Spoke 1 installs purge checkpoint first (root manifest epoch 2); relay installs second (root manifest epoch 3).
			_, err = root.Store.PurgeIssue(rootCtx, toPurge.ID, root.Account, new("advance epoch"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke1)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Restore root from epoch-1 backup.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			// Both relay (which retained root manifest epoch 3) and leaf behind relay
			// must converge without stale-epoch deadlock and remove rolledBack.
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)
			}
			_, err = relay.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "intermediate relay must reconcile rolled-back root task")
			_, err = leaf.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "leaf behind intermediate relay must reconcile rolled-back root task")
		})
	}
}

func TestRelayHubLostAckWithTwoReplacementTasksConverges(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Hub creates rolledBack, spoke pulls and accepts it locally, but the
			// ACK reply to hub is lost (and receipts never arrive).
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Rolled back after lost ACK", Author: root.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			fedClient, err := federation.NewClient(ctx, spoke.Credential.HubURL, spoke.Credential.Token, client.Opts{})
			require.NoError(t, err)
			batch, err := fedClient.OfferRelayDeliveries(ctx, binding.HubProjectID, db.RelayStreamEvent, 100, binding.RelayConfig.ResetEpoch)
			require.NoError(t, err)
			require.NotEmpty(t, batch.Envelopes)
			_, err = spoke.Store.AcceptRelayDeliveries(ctx, binding.RelayConfig.BindingUID, batch)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub and create TWO replacement tasks occupying sequences 1 and 2.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			r1, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Replacement task 1", Author: root.Account,
			})
			require.NoError(t, err)
			r2, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Replacement task 2", Author: root.Account,
			})
			require.NoError(t, err)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}
			_, err = spoke.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "rolled-back task displaced after lost ACK must be removed")
			_, err = spoke.Store.IssueByUID(ctx, r1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, r2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayHubMixedAuthorRollbackConvergesSiblingSpoke(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			sibling := federationtest.NewRelayMatrixNode(t, backend, "sibling-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, sibling, "sibling-project", false)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Author spoke creates a task, followed by a root-created task; sibling syncs both.
			spokeTask, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: author.Project.ID, Title: "Author spoke task", Author: author.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rootTask, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Rolled-back root task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, sibling)
			_, err = sibling.Store.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = sibling.Store.IssueByUID(ctx, rootTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub; author resends spokeTask; sibling must ACK without error
			// and converge by removing rootTask while retaining spokeTask.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			// First pass on author rewinds lost ACKs; second pass resends spokeTask.
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			_ = federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential)
			federationtest.SyncRelayMatrixNode(t, author)
			_, err = root.Store.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, sibling)
			}
			_, err = sibling.Store.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "sibling spoke must retain author-resent task")
			_, err = sibling.Store.IssueByUID(ctx, rootTask.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "sibling spoke must remove rolled-back root task")
		})
	}
}

func TestRelayOfflineLeafDoesNotBlockIntermediateRelayRollback(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Hub creates a root task; ONLY relay syncs (leaf stays offline with
			// pending root-accepted deliveries queued on relay's downstream outbox).
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Rolled back while leaf offline", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub while leaf is STILL offline; relay must immediately reconcile
			// rolledBack so the leaf never receives it when it later reconnects.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = relay.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "offline leaf must not block intermediate relay rollback recovery")

			// When leaf reconnects, it receives the reconciled checkpoint and never sees rolledBack.
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestRelayLeafEarlierEpochRestoreRecoversOwnSyncedTask(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Back up leaf at epoch 1.
			leafEpoch1Backup := collectPreparedRelayBackupRecords(t, leaf.Store)

			// Advance root, relay, and leaf to epoch 2 via a purge.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purged, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge trigger", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = root.Store.PurgeIssue(ctx, purged.ID, root.Account, new("advance epoch"))
			require.NoError(t, err)
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)
			}

			// Leaf creates a task in epoch 2 and syncs it to relay and root.
			leafTask, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Leaf epoch-2 task", Author: leaf.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = root.Store.IssueByUID(ctx, leafTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore leaf's epoch-1 backup. Leaf must obtain a fresh root
			// snapshot through the relay so its own previously synced task returns.
			restoredLeaf := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredLeaf.ImportReplay(ctx, leafEpoch1Backup, db.ImportOptions{}))
			leaf.Store = restoredLeaf

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, leaf)
			}
			got, err := leaf.Store.IssueByUID(ctx, leafTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "leaf must recover its own synced epoch-2 task after restoring an epoch-1 backup")
			require.Equal(t, "Leaf epoch-2 task", got.Title)
		})
	}
}

func TestRelayInterruptedLeafActivationAcrossRepeatedRootRollbacks(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// First rollback advances relay to root manifest 2 and forwards to leaf's epoch 2.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolled1, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "First rolled-back task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, rolled1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			restoredRoot1 := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot1.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot1
			root.Serve(t)
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}

			// Leaf installs manifest 2 locally, then stops BEFORE activating epoch 2 on relay.
			leafBinding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			leafFedClient, err := federation.NewClient(ctx, leaf.Credential.HubURL, leaf.Credential.Token, client.Opts{})
			require.NoError(t, err)
			cp1, err := leafFedClient.RelayReset(ctx, leafBinding.HubProjectID, 0)
			require.NoError(t, err)
			require.NoError(t, leaf.Store.InstallRelayReset(ctx, leafBinding.RelayConfig.BindingUID, cp1.Manifest, cp1.Snapshot, cp1.Translation, db.RelayResetInstallOptions{RootRollback: true}))
			leafBinding, err = leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			require.Equal(t, int64(2), leafBinding.RelayConfig.ResetEpoch)

			// Leaf also creates a local task while activation is interrupted;
			// installing manifest 3 must preserve and deliver this local task.
			leafLocal, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Leaf local edit during interrupted activation", Author: leaf.Account,
			})
			require.NoError(t, err)

			// Second rollback with an additional retained task advances relay to root manifest 3.
			rootCtx2 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolled2, _, err := root.Store.CreateIssue(rootCtx2, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Second rolled-back task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.IssueByUID(ctx, rolled2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			restoredRoot2 := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot2.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot2
			root.Serve(t)
			rootCtx3 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			retainedTask, _, err := root.Store.CreateIssue(rootCtx3, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Retained after second rollback", Author: root.Account,
			})
			require.NoError(t, err)
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = relay.Store.IssueByUID(ctx, retainedTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Leaf reconnects: it must install manifest 3 before activating epoch 2,
			// converge on retainedTask, and push leafLocal to relay and root.
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, leaf)
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			got, err := leaf.Store.IssueByUID(ctx, retainedTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "leaf must receive retainedTask from manifest 3 instead of activating stale manifest 2")
			require.Equal(t, "Retained after second rollback", got.Title)
			_, err = leaf.Store.IssueByUID(ctx, rolled2.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			gotLeafLocal, err := root.Store.IssueByUID(ctx, leafLocal.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "local task created during interrupted activation must reach root")
			require.Equal(t, "Leaf local edit during interrupted activation", gotLeafLocal.Title)
		})
	}
}

func TestRelayInterruptedLeafActivationAfterFailedFirstPush(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// First rollback advances relay to root manifest 2 while leaf is offline.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolled1, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "First rolled-back task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, rolled1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			restoredRoot1 := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot1.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot1
			root.Serve(t)
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}

			// Back up relay BEFORE leaf activates epoch 2 so we can restore relay
			// to the pre-activation state after leaf's first push emits and fails.
			relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

			// Leaf installs manifest 2 and activates epoch 2, creates a local task,
			// then fails its very first /relay:accept push (setting EventEmitted > 0
			// while EventAcknowledged == 0, EventAccepted == 0, ReceiptAccepted == 0).
			failAccept := false
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failAccept && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"status":503,"error":{"code":"unavailable","message":"transient push failure"}}`))
					return
				}
				relay.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			leafBinding, err := leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			proxyCred := leaf.Credential
			proxyCred.HubURL = proxy.URL
			require.NoError(t, federation.SyncFederationOnce(ctx, leaf.Store, leafBinding, proxyCred))

			leafLocal, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Local task after failed first push", Author: leaf.Account,
			})
			require.NoError(t, err)

			failAccept = true
			leafBinding, err = leaf.Store.FederationBindingByProject(ctx, leaf.Project.ID)
			require.NoError(t, err)
			require.Equal(t, int64(2), leafBinding.RelayConfig.ResetEpoch)
			require.Error(t, federation.SyncFederationOnce(ctx, leaf.Store, leafBinding, proxyCred))

			state, err := leaf.Store.RelayBindingCursorState(ctx, leafBinding.RelayConfig.BindingUID, leafBinding.RelayConfig.ResetEpoch)
			require.NoError(t, err)
			require.Greater(t, state.EventEmitted, int64(0), "failed first push must have marked EventEmitted > 0")
			require.Zero(t, state.EventAcknowledged)
			require.Zero(t, state.EventAccepted)
			require.Zero(t, state.ReceiptAccepted)

			// Restore relay to its pre-activation backup (leaf hop still at epoch 1),
			// then perform a second root rollback with a retained task so relay
			// prepares root manifest 3 for leaf's epoch 2.
			restoredRelay := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
			relay.Store = restoredRelay
			relay.Serve(t)

			rootCtx2 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolled2, _, err := root.Store.CreateIssue(rootCtx2, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Second rolled-back task after failed push", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			_, err = relay.Store.IssueByUID(ctx, rolled2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			restoredRoot2 := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot2.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot2
			root.Serve(t)
			rootCtx3 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			retainedTask, _, err := root.Store.CreateIssue(rootCtx3, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Retained after failed-push rollback", Author: root.Account,
			})
			require.NoError(t, err)
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = relay.Store.IssueByUID(ctx, retainedTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Leaf reconnects: despite EventEmitted > 0 from the failed push, its
			// VERY FIRST reconnect must immediately supersede stale manifest 2 with
			// manifest 3 (receiving retainedTask right away), AND deliver leafLocal
			// all the way to root.
			federationtest.SyncRelayMatrixNode(t, leaf)
			got, err := leaf.Store.IssueByUID(ctx, retainedTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "leaf must immediately install manifest 3 on its first reconnect after a failed first push")
			require.Equal(t, "Retained after failed-push rollback", got.Title)

			cpMeta, err := leaf.Store.RelayCheckpointMetadata(ctx, leaf.Project.UID)
			require.NoError(t, err)
			require.Equal(t, int64(3), cpMeta.InstalledRootEpoch, "leaf must install root manifest 3 on its very first reconnect")

			for range 2 {
				federationtest.SyncRelayMatrixNode(t, leaf)
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			gotLeafLocal, err := root.Store.IssueByUID(ctx, leafLocal.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "local task from failed first push must reach root")
			require.Equal(t, "Local task after failed first push", gotLeafLocal.Title)
		})
	}
}

func TestRelayHubLostAckWithSequenceGapAndOfflineLeafConverges(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Root creates an obsolete task. Relay pulls the event, then loses the ACK
			// so neither receipt delivery nor hub ack finishes (leaf stays offline).
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			obsolete, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Obsolete gap task", Author: root.Account,
			})
			require.NoError(t, err)

			relayBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			relayFedClient, err := federation.NewClient(ctx, relay.Credential.HubURL, relay.Credential.Token, client.Opts{})
			require.NoError(t, err)
			batch, err := relayFedClient.OfferRelayDeliveries(ctx, relayBinding.HubProjectID, db.RelayStreamEvent, 100, relayBinding.RelayConfig.ResetEpoch)
			require.NoError(t, err)
			require.NotEmpty(t, batch.Envelopes)
			_, err = relay.Store.AcceptRelayDeliveries(ctx, relayBinding.RelayConfig.BindingUID, batch)
			require.NoError(t, err)
			_, err = relay.Store.IssueByUID(ctx, obsolete.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub, enroll another spoke (advancing outbox IDs to create a sequence gap),
			// then create a replacement root task.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)
			extraSpoke := federationtest.NewRelayMatrixNode(t, backend, "extra-member")
			federationtest.EnrollRelayMatrixReplica(t, root, extraSpoke, "extra-project", false)
			federationtest.SyncRelayMatrixNode(t, extraSpoke)

			rootCtx2 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			replacement, _, err := root.Store.CreateIssue(rootCtx2, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Replacement after gap", Author: root.Account,
			})
			require.NoError(t, err)

			// Relay must detect the displaced sequence across the gap, reconcile even
			// while leaf is offline without a receipt for obsolete, and keep replacement.
			for range 4 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}
			_, err = relay.Store.IssueByUID(ctx, obsolete.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "obsolete task displaced across a sequence gap must be reconciled")
			_, err = relay.Store.IssueByUID(ctx, replacement.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Leaf reconnects and never observes the obsolete task.
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, obsolete.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = leaf.Store.IssueByUID(ctx, replacement.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayPostRollbackTaskKeepsVerifiedAttributionOnLeaf(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-member")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			rolledBack, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Rolled back before post-rollback task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)
			_, err = leaf.Store.IssueByUID(ctx, rolledBack.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub; relay reconciles rollback while leaf stays offline.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}

			// Create a new root task AFTER relay recovery and sync it to relay
			// BEFORE leaf reconnects and activates epoch 2.
			rootCtx2 := db.WithRootAttribution(ctx, root.Signer, root.Account)
			postRollback, _, err := root.Store.CreateIssue(rootCtx2, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Post-rollback verified task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			// Leaf syncs: pulls epoch-1 receipts, installs/activates epoch 2,
			// and receives postRollback with full verified creator attribution.
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, leaf)
			}
			_, err = leaf.Store.IssueByUID(ctx, postRollback.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			proof, err := leaf.Store.EntityAttribution(ctx, root.Project.UID, "issue", postRollback.UID)
			require.NoError(t, err, "post-rollback task must retain verified creator attribution on leaf")
			require.Equal(t, root.Account, proof.SourceActor)
			pin, err := leaf.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.NoError(t, db.VerifyRootReceipt(pin, proof))
		})
	}
}

func TestRelayHubRestoreSpokeBFirstStillRecoversSpokeAEpoch2Task(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spokeA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a")
			spokeB := federationtest.NewRelayMatrixNode(t, backend, "spoke-b")
			federationtest.EnrollRelayMatrixReplica(t, root, spokeA, "spoke-a-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, spokeB, "spoke-b-project", false)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			// Create two root tasks before backup: purge the first before backup to
			// require epoch 2, and purge the second right after restore before
			// reconnecting Spoke B so manifest 3 carries a post-restore purge.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purged, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge before backup", Author: root.Account,
			})
			require.NoError(t, err)
			purgedAfterRestore, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge after restore before spoke B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)
			_, err = root.Store.PurgeIssue(ctx, purged.ID, root.Account, new("trigger epoch 2"))
			require.NoError(t, err)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Spoke A advances to epoch 2 (manifest 2) and syncs a new task.
			federationtest.SyncRelayMatrixNode(t, spokeA)
			spokeATask, _, err := spokeA.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeA.Project.ID, Title: "Spoke A epoch-2 acknowledged task", Author: spokeA.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			_, err = root.Store.IssueByUID(ctx, spokeATask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore hub to the post-purge backup, purge the second task immediately,
			// and reconnect Spoke B FIRST (advancing root manifest epoch to 3 before
			// Spoke A reconnects).
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)
			restoredPurged, err := root.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, restoredPurged.ID, root.Account, new("purge after hub restore"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			// Spoke A reconnects after Spoke B: it already activated epoch 2, so it
			// must rewind and replay its acknowledged task back to the restored hub,
			// AND still install the replacement checkpoint so it drops the task
			// purged after the hub restore.
			bindingA, err := spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spokeA.Store, bindingA, spokeA.Credential)
			require.ErrorContains(t, err, "root hub lost")

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, spokeB)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, spokeA, spokeB} {
				got, gotErr := node.Store.IssueByUID(ctx, spokeATask.UID, db.IncludeDeletedNo)
				require.NoError(t, gotErr, "node %s must have Spoke A's acknowledged epoch-2 task", node.Account)
				require.Equal(t, "Spoke A epoch-2 acknowledged task", got.Title)
				_, purgedErr := node.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, purgedErr, db.ErrNotFound, "node %s must drop task purged after hub restore", node.Account)
			}
		})
	}
}

func TestRelayHubRestoreSpokeBFirstIntermediateRelayFailedFirstPush(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spokeA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a-relay")
			childA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a-child")
			spokeB := federationtest.NewRelayMatrixNode(t, backend, "spoke-b")
			federationtest.EnrollRelayMatrixReplica(t, root, spokeA, "spoke-a-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, spokeB, "spoke-b-project", false)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)
			federationtest.EnrollRelayMatrixReplica(t, spokeA, childA, "child-a-project", false)
			federationtest.SyncRelayMatrixNode(t, childA)

			// Create two root tasks before backup: purge the first before backup to
			// require epoch 2, and purge the second immediately after restore to verify
			// the intermediate relay fallback still installs the replacement purge.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purgedBeforeBackup, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge before intermediate relay backup", Author: root.Account,
			})
			require.NoError(t, err)
			purgedAfterRestore, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge after restore before spoke B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, childA)
			federationtest.SyncRelayMatrixNode(t, spokeB)
			_, err = root.Store.PurgeIssue(ctx, purgedBeforeBackup.ID, root.Account, new("trigger epoch 2"))
			require.NoError(t, err)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Spoke A advances to epoch 2 (manifest 2) and syncs its child, creates a
			// local task, and fails its first push to root with HTTP 503 (leaving
			// EventEmitted > 0, EventAcknowledged == 0, EventAccepted == 0, ReceiptAccepted == 0).
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, childA)
			spokeATask, _, err := spokeA.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeA.Project.ID, Title: "Intermediate relay failed-push task", Author: spokeA.Account,
			})
			require.NoError(t, err)

			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"status":503,"error":{"code":"unavailable","message":"transient push failure"}}`))
					return
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			bindingA, err := spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			proxyCred := spokeA.Credential
			proxyCred.HubURL = proxy.URL
			require.Error(t, federation.SyncFederationOnce(ctx, spokeA.Store, bindingA, proxyCred))

			// Restore hub to the post-purge backup, purge the second task immediately,
			// and reconnect Spoke B first (advancing root manifest epoch to 3 before
			// Spoke A reconnects).
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)
			restoredPurged, err := root.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, restoredPurged.ID, root.Account, new("purge after hub restore"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			// Spoke A (an intermediate relay with an active child enrollment and
			// pending local edit) must NOT stall with federation reset blocked by
			// pending push, AND even if the replacement checkpoint fetch fails
			// once with HTTP 503 after activating epoch 2, the durable replacement
			// requirement must ensure the post-restore purge still installs on
			// Spoke A and propagates to child A on retry.
			var failReplacementOnce atomic.Bool
			failReplacementOnce.Store(true)
			interruptProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/relay/reset") &&
					r.URL.Query().Get("epoch") == "3" && r.URL.Query().Get("min_root_epoch") == "3" &&
					failReplacementOnce.CompareAndSwap(true, false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"status":503,"error":{"code":"unavailable","message":"interrupted replacement checkpoint fetch"}}`))
					return
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(interruptProxy.Close)
			interruptCred := spokeA.Credential
			interruptCred.HubURL = interruptProxy.URL
			bindingA, err = spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			require.Error(t, federation.SyncFederationOnce(ctx, spokeA.Store, bindingA, interruptCred))
			require.False(t, failReplacementOnce.Load(), "replacement checkpoint fetch must have been intercepted once with HTTP 503")

			for range 4 {
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, childA)
				federationtest.SyncRelayMatrixNode(t, spokeB)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, spokeA, childA, spokeB} {
				got, gotErr := node.Store.IssueByUID(ctx, spokeATask.UID, db.IncludeDeletedNo)
				require.NoError(t, gotErr, "node %s must receive intermediate relay task after recovery", node.Account)
				require.Equal(t, "Intermediate relay failed-push task", got.Title)
				_, purgedErr := node.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, purgedErr, db.ErrNotFound, "node %s must drop task purged after restore", node.Account)
			}
		})
	}
}

func TestRelayRestoreForwardsReissuedReceiptAcrossCheckpointActivation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-member")
			child := federationtest.NewRelayMatrixNode(t, backend, "child-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", true)
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, child, "child-project", true)
			federationtest.SyncRelayMatrixNode(t, child)

			// Trigger a purge so relay prepares a forwarded checkpoint for child
			// before the root backup, while keeping child offline through the
			// subsequent root restore and receipt reissuance.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purged, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Prepare forwarded checkpoint", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, child)
			_, err = root.Store.PurgeIssue(ctx, purged.ID, root.Account, new("prepare child reset"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)

			records := collectPreparedRelayBackupRecords(t, root.Store)

			first, event, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: author.Project.ID, Title: "Retained edit across child reset activation", Author: author.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, relay)

			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			_, _, err = restored.CreateIssue(db.WithRootAttribution(ctx, root.Signer, root.Account), db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "New root edit displacing receipt position", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			_, _, err = author.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: author.Project.ID, Title: "Trigger receipt reissuance", Author: author.Account,
			})
			require.NoError(t, err)
			binding, err := author.Store.FederationBindingByProject(ctx, author.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, author.Store, binding, author.Credential), "root hub lost")
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, author)
				federationtest.SyncRelayMatrixNode(t, relay)
			}

			// Child reconnects after staying offline through checkpoint preparation
			// and receipt reissuance: activation must carry forward the reissued
			// receipt (stored under eventUID:digest) so child has verified attribution.
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, child)
			}
			got, err := child.Store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "Retained edit across child reset activation", got.Title)
			proof, err := child.Store.EntityAttribution(ctx, root.Project.UID, "issue", first.UID)
			require.NoError(t, err, "child must retain verified attribution from reissued receipt across checkpoint activation")
			require.Equal(t, event.Actor, proof.SourceActor)
			pin, err := child.Store.RootAuthority(ctx, root.Project.UID)
			require.NoError(t, err)
			require.NoError(t, db.VerifyRootReceipt(pin, proof))
		})
	}
}

func TestRelayHubRestoreReusedEpochDifferentSnapshotReplacesSpokeAndLeaveCleansPendingMeta(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend+"/reused_epoch_different_snapshot", func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spokeA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a")
			spokeB := federationtest.NewRelayMatrixNode(t, backend, "spoke-b")
			federationtest.EnrollRelayMatrixReplica(t, root, spokeA, "spoke-a-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, spokeB, "spoke-b-project", false)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purgedBeforeBackup, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge before backup", Author: root.Account,
			})
			require.NoError(t, err)
			purgedAfterRestore, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purge after restore reusing epoch 2", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)
			_, err = root.Store.PurgeIssue(ctx, purgedBeforeBackup.ID, root.Account, new("trigger epoch 2"))
			require.NoError(t, err)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// BOTH Spoke B and Spoke A install pre-restore epoch 2 (containing purgedAfterRestore).
			federationtest.SyncRelayMatrixNode(t, spokeB)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			spokeATask, _, err := spokeA.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeA.Project.ID, Title: "Spoke A epoch-2 task", Author: spokeA.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)

			// Restore hub and purge purgedAfterRestore BEFORE reconnecting Spoke B.
			// The restored hub mints a NEW epoch-2 checkpoint with a DIFFERENT
			// snapshot digest excluding purgedAfterRestore.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)
			restoredPurged, err := root.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, restoredPurged.ID, root.Account, new("purge after restore"))
			require.NoError(t, err)

			// Spoke B reconnects FIRST: despite matching epoch 2 == 2, the snapshot
			// digest differs, so Spoke B must record pending replacement epoch 3,
			// install epoch 3, and drop purgedAfterRestore immediately.
			federationtest.SyncRelayMatrixNode(t, spokeB)
			_, err = spokeB.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "Spoke B must drop task purged in a reused epoch-2 snapshot")

			// Spoke A reconnects next, replays its acknowledged task, and also drops purgedAfterRestore.
			bindingA, err := spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, spokeA.Store, bindingA, spokeA.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, spokeB)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, spokeA, spokeB} {
				_, gotErr := node.Store.IssueByUID(ctx, spokeATask.UID, db.IncludeDeletedNo)
				require.NoError(t, gotErr, "node %s must have Spoke A's task", node.Account)
				_, purgedErr := node.Store.IssueByUID(ctx, purgedAfterRestore.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, purgedErr, db.ErrNotFound, "node %s must drop task purged after restore", node.Account)
			}
		})

		for _, localDetach := range []bool{false, true} {
			mode := "ordinary_leave"
			if localDetach {
				mode = "local_detach"
			}
			t.Run(backend+"/"+mode+"_clears_pending_replacement_meta", func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-leave")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-leave-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				cursorStore := spoke.Store
				require.NoError(t, cursorStore.RecordRelayPendingReplacementRootEpoch(ctx, spoke.Project.UID, 3))
				pending, err := cursorStore.RelayPendingReplacementRootEpoch(ctx, spoke.Project.UID)
				require.NoError(t, err)
				require.Equal(t, int64(3), pending)

				if localDetach {
					_, err = spoke.Store.(db.RelayLocalDetacher).DetachRelayReplicaLocally(ctx, spoke.Project.ID)
				} else {
					_, err = spoke.Store.LeaveFederationReplica(ctx, spoke.Project.ID)
				}
				require.NoError(t, err)

				pending, err = cursorStore.RelayPendingReplacementRootEpoch(ctx, spoke.Project.UID)
				require.NoError(t, err)
				require.Zero(t, pending)
				wantKey := db.RelayPendingReplacementRootEpochKey(spoke.Project.UID)
				for rec, metaErr := range spoke.Store.ExportMeta(ctx) {
					require.NoError(t, metaErr)
					require.NotEqual(t, wantKey, rec.Key, "%s must remove pending replacement root epoch meta key", mode)
				}
			})
		}
	}
}

func TestRelaySameEpochHubRestoreWithPostRestorePurgeReplaysAcknowledgedEdit(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-same-epoch")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-same-epoch-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Create an unrelated root issue before backup, then back up the hub.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated purge target", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Spoke creates and syncs a new task in the same epoch (epoch 1).
			spokeTask, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID, Title: "Acknowledged edit before same-epoch restore", Author: spoke.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)
			_, err = root.Store.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Restore the hub to the backup (same epoch 1) and purge the unrelated
			// issue before reconnecting so handshake reports ResetRequired=true.
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)
			restoredPurge, err := root.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, restoredPurge.ID, root.Account, new("purge after same-epoch restore"))
			require.NoError(t, err)

			// Spoke must rewind its lost acknowledged edit even though ResetRequired
			// is true, replay it before installing the reset checkpoint, and drop
			// the purged issue without stalling on omitted receipt history.
			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential), "root hub lost")

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, spoke} {
				got, gotErr := node.Store.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
				require.NoError(t, gotErr, "node %s must retain spoke's acknowledged task", node.Account)
				require.Equal(t, "Acknowledged edit before same-epoch restore", got.Title)
				_, purgeErr := node.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, purgeErr, db.ErrNotFound, "node %s must drop purged issue", node.Account)
			}
		})
	}
}

func TestRelayRootRestoreWithPurgeAndLeafTaskDropsRolledBackRootTasks(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-purge-rb")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-purge-rb")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-purge-rb-proj", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-purge-rb-proj", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			keep, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Keep across restore", Author: root.Account,
			})
			require.NoError(t, err)
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated purge target", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Create a leaf-authored task after backup so the rolled-back root
			// suffix contains both non-root and root-authored receipts.
			leafTask, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf.Project.ID, Title: "Leaf task survives root restore", Author: leaf.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			var rolledBack []db.Issue
			for i := range 5 {
				iss, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: fmt.Sprintf("Rolled back root %d", i+1), Author: root.Account,
				})
				require.NoError(t, err)
				rolledBack = append(rolledBack, iss)
			}
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Restore the root from backup and purge an unrelated issue so
			// ResetRequired is true on reconnect.
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)

			p, err := root.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(ctx, p.ID, root.Account, new("unrelated purge after restore"))
			require.NoError(t, err)

			relayBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, relay.Store, relayBinding, relay.Credential), "root hub lost")

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)
			}
			for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
				_, err := node.Store.IssueByUID(ctx, keep.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "node %s missing kept task", node.Account)
				_, err = node.Store.IssueByUID(ctx, leafTask.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "node %s missing leaf task", node.Account)
				_, purgeErr := node.Store.IssueByUID(ctx, toPurge.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, purgeErr, db.ErrNotFound, "node %s still has purged task", node.Account)
				for _, rb := range rolledBack {
					_, rbErr := node.Store.IssueByUID(ctx, rb.UID, db.IncludeDeletedYes)
					require.ErrorIs(t, rbErr, db.ErrNotFound, "node %s still has %s", node.Account, rb.Title)
				}
			}
		})
	}
}

func TestRelayIntermediateRelayBackupRestoreAfterLeafAcceptConverges(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, leafWritesBeforeRelaySync := range []bool{false, true} {
			mode := "relay_syncs_first"
			if leafWritesBeforeRelaySync {
				mode = "leaf_writes_before_relay_sync"
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
				leaf1 := federationtest.NewRelayMatrixNode(t, backend, "leaf-one")
				leaf2 := federationtest.NewRelayMatrixNode(t, backend, "leaf-two")
				federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.EnrollRelayMatrixReplica(t, relay, leaf1, "leaf-one-proj", false)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.EnrollRelayMatrixReplica(t, relay, leaf2, "leaf-two-proj", false)
				federationtest.SyncRelayMatrixNode(t, leaf2)

				// Leaf 1 creates L1 and syncs to Relay; back up Relay before it
				// forwards L1 to Root.
				leafTask1, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: leaf1.Project.ID, Title: "Leaf L1 before relay backup", Author: leaf1.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, leaf1)

				relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

				// Forward L1 to Root, add Root R1 and Leaf L2, and converge all nodes.
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, leaf2)
				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				rootTask1, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Root R1 after relay backup", Author: root.Account,
				})
				require.NoError(t, err)
				leafTask2, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: leaf1.Project.ID, Title: "Leaf L2 after relay backup", Author: leaf1.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, leaf2)

				// Restore Relay from the pre-forward backup.
				restoredRelay := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
				relay.Store = restoredRelay
				relay.Serve(t)

				expected := []db.Issue{leafTask1, leafTask2, rootTask1}
				if leafWritesBeforeRelaySync {
					// Leaf 1 creates a new unforwarded task L3 and pushes it to
					// the restored Relay before Relay catches up with Root.
					leafTask3, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: leaf1.Project.ID, Title: "Leaf L3 after relay restore", Author: leaf1.Account,
					})
					require.NoError(t, err)
					expected = append(expected, leafTask3)
					leaf1Binding, err := leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
					require.NoError(t, err)
					require.ErrorContains(t, federation.SyncFederationOnce(ctx, leaf1.Store, leaf1Binding, leaf1.Credential), "root hub lost")
					federationtest.SyncRelayMatrixNode(t, leaf1)
				}

				federationtest.SyncRelayMatrixNode(t, relay)
				if !leafWritesBeforeRelaySync {
					leaf1Binding, err := leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
					require.NoError(t, err)
					require.ErrorContains(t, federation.SyncFederationOnce(ctx, leaf1.Store, leaf1Binding, leaf1.Credential), "root hub lost")
				}
				for range 3 {
					federationtest.SyncRelayMatrixNode(t, relay)
					federationtest.SyncRelayMatrixNode(t, leaf1)
					federationtest.SyncRelayMatrixNode(t, leaf2)
				}

				for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf1, leaf2} {
					for _, iss := range expected {
						got, gErr := node.Store.IssueByUID(ctx, iss.UID, db.IncludeDeletedNo)
						require.NoError(t, gErr, "node %s missing %s", node.Account, iss.Title)
						require.Equal(t, iss.Title, got.Title)
					}
				}
			})
		}
	}
}

func TestRelayRestoredIntermediateRelayDoesNotResurrectPurgedLeafTask(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
			leaf1 := federationtest.NewRelayMatrixNode(t, backend, "leaf-one")
			leaf2 := federationtest.NewRelayMatrixNode(t, backend, "leaf-two")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf1, "leaf-one-proj", false)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf2, "leaf-two-proj", false)
			federationtest.SyncRelayMatrixNode(t, leaf2)

			// 1. Back up the relay after accepting leaf task L1, before forwarding it.
			l1, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf1.Project.ID, Title: "Leaf L1 before relay backup", Author: leaf1.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf1)

			relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

			// 2. Converge L1, create and converge leaf task L2 (plus a comment on L2),
			// then purge L2 at the root.
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			federationtest.SyncRelayMatrixNode(t, leaf2)

			l2, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf1.Project.ID, Title: "Leaf L2 to be purged at root", Author: leaf1.Account,
			})
			require.NoError(t, err)
			_, _, err = leaf1.Store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: l2.ID, Author: leaf1.Account, Body: "Comment on L2 before purge",
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			federationtest.SyncRelayMatrixNode(t, leaf2)

			rootL2, err := root.Store.IssueByUID(ctx, l2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			_, err = root.Store.PurgeIssue(rootCtx, rootL2.ID, root.Account, nil)
			require.NoError(t, err)

			// 3. Restore the relay and sync it first. Sync the authoring leaf twice,
			// then all nodes three times.
			restoredRelay := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
			relay.Store = restoredRelay
			relay.Serve(t)

			federationtest.SyncRelayMatrixNode(t, relay)

			leaf1Binding, err := leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, leaf1.Store, leaf1Binding, leaf1.Credential), "root hub lost")
			federationtest.SyncRelayMatrixNode(t, leaf1)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, leaf2)
			}

			for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf1, leaf2} {
				gotL1, gErr := node.Store.IssueByUID(ctx, l1.UID, db.IncludeDeletedNo)
				require.NoError(t, gErr, "node %s missing L1", node.Account)
				require.Equal(t, l1.Title, gotL1.Title)

				_, gErr = node.Store.IssueByUID(ctx, l2.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, gErr, db.ErrNotFound, "node %s resurrected purged task L2", node.Account)
			}
		})
	}
}

func TestRelayRestoredIntermediateRelayWithPendingArtifactCatchesUp(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, withUnuploadedArtifact := range []bool{false, true} {
			name := backend + "/already_uploaded"
			if withUnuploadedArtifact {
				name = backend + "/with_unuploaded_artifact"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
				leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-one")
				federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-one-proj", false)
				federationtest.SyncRelayMatrixNode(t, leaf)

				// 1. Converge a leaf task (and a second task when testing an
				// un-uploaded artifact), retain embedding on the relay, and back up
				// before uploading it.
				leafTask, _, err := leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: leaf.Project.ID, Title: "Leaf task with embedding", Author: leaf.Account,
				})
				require.NoError(t, err)
				var extraTask db.Issue
				if withUnuploadedArtifact {
					extraTask, _, err = leaf.Store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: leaf.Project.ID, Title: "Second task for post-restore embedding", Author: leaf.Account,
					})
					require.NoError(t, err)
				}
				for range 2 {
					federationtest.SyncRelayMatrixNode(t, leaf)
					federationtest.SyncRelayMatrixNode(t, relay)
				}

				relayTask, err := relay.Store.IssueByUID(ctx, leafTask.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artifact := relayBackupArtifact(t, root, relayTask)
				durable, err := relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artifact)
				require.NoError(t, err)
				require.True(t, durable)

				relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

				// 2. Sync the artifact, create and converge another root task, then
				// restore the relay.
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				newerRootTask, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Newer root task after relay backup", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)

				restoredRelay := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
				relay.Store = restoredRelay
				relay.Serve(t)

				var unuploadedDigest string
				if withUnuploadedArtifact {
					relayExtra, rErr := relay.Store.IssueByUID(ctx, extraTask.UID, db.IncludeDeletedNo)
					require.NoError(t, rErr)
					extraArtifact := relayBackupArtifact(t, root, relayExtra)
					extraDurable, rErr := relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, extraArtifact)
					require.NoError(t, rErr)
					require.True(t, extraDurable)
					unuploadedDigest = extraArtifact.Digest
				}

				// 3. Retry synchronization three times; catch-up must advance past
				// epoch 1 without reporting federation reset blocked by pending push.
				for range 3 {
					federationtest.SyncRelayMatrixNode(t, relay)
					federationtest.SyncRelayMatrixNode(t, leaf)
				}

				relayBinding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
				require.NoError(t, err)
				require.NotNil(t, relayBinding.RelayConfig)
				require.Greater(t, relayBinding.RelayConfig.ResetEpoch, int64(1), "relay must advance past epoch 1")

				for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
					gotNewer, gErr := node.Store.IssueByUID(ctx, newerRootTask.UID, db.IncludeDeletedNo)
					require.NoError(t, gErr, "node %s missing newer root task", node.Account)
					require.Equal(t, newerRootTask.Title, gotNewer.Title)
				}
				storedArt, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artifact.Digest)
				require.NoError(t, err)
				require.Equal(t, artifact.Digest, storedArt.Digest)
				if withUnuploadedArtifact {
					storedExtra, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, unuploadedDigest)
					require.NoError(t, err)
					require.Equal(t, unuploadedDigest, storedExtra.Digest)
				}
			})
		}
	}
}

func TestRelayPendingArtifactOnPurgedIssueDoesNotBlockPurgeConvergence(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
			leaf1 := federationtest.NewRelayMatrixNode(t, backend, "leaf-author")
			leaf2 := federationtest.NewRelayMatrixNode(t, backend, "leaf-sibling")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf1, "leaf-author-proj", false)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf2, "leaf-sibling-proj", false)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			federationtest.SyncRelayMatrixNode(t, leaf2)

			// 1. Back up the relay after accepting L1 from leaf1, before forwarding L1.
			l1, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf1.Project.ID, Title: "Leaf task L1", Author: leaf1.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, leaf1)
			relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

			// 2. Converge L1, create and converge L2, then retain unuploaded
			// embeddings for both L2 (about to be purged) and L1 (stays live) on leaf1.
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, leaf2)
			}
			l2, _, err := leaf1.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: leaf1.Project.ID, Title: "Leaf task L2 to purge with pending artifact", Author: leaf1.Account,
			})
			require.NoError(t, err)
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf2)
			}

			leafL2, err := leaf1.Store.IssueByUID(ctx, l2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			l2Art := relayBackupArtifact(t, root, leafL2)
			durable, err := leaf1.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, l2Art)
			require.NoError(t, err)
			require.True(t, durable)

			leafL1, err := leaf1.Store.IssueByUID(ctx, l1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			l1Art := relayBackupArtifact(t, root, leafL1)
			durable, err = leaf1.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, l1Art)
			require.NoError(t, err)
			require.True(t, durable)

			// 3. Purge L2 on root.
			rootL2, err := root.Store.IssueByUID(ctx, l2.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			_, err = root.Store.PurgeIssue(rootCtx, rootL2.ID, root.Account, nil)
			require.NoError(t, err)

			// 4. Restore relay, sync relay first, leaf1 twice (expecting rewind
			// then convergence), then all nodes three times.
			restoredRelay := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
			relay.Store = restoredRelay
			relay.Serve(t)

			federationtest.SyncRelayMatrixNode(t, relay)

			leaf1Binding, err := leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
			require.NoError(t, err)
			_ = federation.SyncFederationOnce(ctx, leaf1.Store, leaf1Binding, leaf1.Credential)
			for range 3 {
				leaf1Binding, err = leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnce(ctx, leaf1.Store, leaf1Binding, leaf1.Credential))
			}

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf1)
				federationtest.SyncRelayMatrixNode(t, leaf2)
			}

			leaf1Binding, err = leaf1.Store.FederationBindingByProject(ctx, leaf1.Project.ID)
			require.NoError(t, err)
			require.Greater(t, leaf1Binding.RelayConfig.ResetEpoch, int64(1), "leaf1 must advance past epoch 1 after purge")

			for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf1, leaf2} {
				_, gErr := node.Store.IssueByUID(ctx, l2.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, gErr, db.ErrNotFound, "node %s still has purged L2", node.Account)
				_, gErr = node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, l2Art.Digest)
				require.ErrorIs(t, gErr, db.ErrNotFound, "node %s still has purged L2 artifact", node.Account)
				storedL1, gErr := node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, l1Art.Digest)
				require.NoError(t, gErr, "node %s missing live L1 artifact", node.Account)
				require.Equal(t, l1Art.Digest, storedL1.Digest)
			}
		})
	}
}

func TestRelayRestoredRelayPreservesLocalIssueAndEmbeddingAcrossCatchUp(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
			leaf := federationtest.NewRelayMatrixNode(t, backend, "leaf-one")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.EnrollRelayMatrixReplica(t, relay, leaf, "leaf-one-proj", false)
			federationtest.SyncRelayMatrixNode(t, leaf)

			relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

			// Advance root and relay past the backup.
			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			newerRoot, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Newer root task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)
			federationtest.SyncRelayMatrixNode(t, leaf)

			// Restore relay behind newer root work, then create a local issue
			// AND retain its durable embedding before syncing.
			restoredRelay := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
			relay.Store = restoredRelay
			relay.Serve(t)

			localIssue, _, err := relay.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: relay.Project.ID, Title: "Post-restore local issue with embedding", Author: relay.Account,
			})
			require.NoError(t, err)
			localArt := relayBackupArtifact(t, root, localIssue)
			durable, err := relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, localArt)
			require.NoError(t, err)
			require.True(t, durable)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
				federationtest.SyncRelayMatrixNode(t, leaf)
			}

			for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
				_, gErr := node.Store.IssueByUID(ctx, newerRoot.UID, db.IncludeDeletedNo)
				require.NoError(t, gErr, "node %s missing newer root task", node.Account)
				_, gErr = node.Store.IssueByUID(ctx, localIssue.UID, db.IncludeDeletedNo)
				require.NoError(t, gErr, "node %s missing post-restore local issue", node.Account)
				gotArt, gErr := node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, localArt.Digest)
				require.NoError(t, gErr, "node %s missing durable embedding for post-restore local issue", node.Account)
				require.Equal(t, localArt.Digest, gotArt.Digest)
			}
		})
	}
}

func TestRelayArtifactOnlyAdvancementDetectedOnRestore(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			relay := federationtest.NewRelayMatrixNode(t, backend, "relay-mid")
			federationtest.EnrollRelayMatrixReplica(t, root, relay, "relay-mid-proj", true)
			federationtest.SyncRelayMatrixNode(t, relay)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Artifact issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Artifact issue B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, relay)

			// Retain artifact A on relay and back up before uploading A.
			relayA, err := relay.Store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artA := relayBackupArtifact(t, root, relayA)
			durable, err := relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)

			relayBackup := collectPreparedRelayBackupRecords(t, relay.Store)

			// Upload artifact A and artifact B without any issue edits.
			relayB, err := relay.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artB := relayBackupArtifact(t, root, relayB)
			durable, err = relay.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)

			federationtest.SyncRelayMatrixNode(t, relay)

			// Restore relay from backup (artifact A pending, B absent, event/receipt
			// cursors identical to root) and sync three times.
			restoredRelay := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRelay.ImportReplay(ctx, relayBackup, db.ImportOptions{}))
			relay.Store = restoredRelay
			relay.Serve(t)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, relay)
			}

			binding, err := relay.Store.FederationBindingByProject(ctx, relay.Project.ID)
			require.NoError(t, err)
			require.Greater(t, binding.RelayConfig.ResetEpoch, int64(1), "artifact-only advancement must trigger catch-up epoch advance")

			for _, node := range []*federationtest.RelayMatrixNode{root, relay} {
				gotA, gErr := node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
				require.NoError(t, gErr, "node %s missing artifact A", node.Account)
				require.Equal(t, artA.Digest, gotA.Digest)
				gotB, gErr := node.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
				require.NoError(t, gErr, "node %s missing artifact B", node.Account)
				require.Equal(t, artB.Digest, gotB.Digest)
			}
		})
	}
}

func TestRelayRestoredHubRewindsAcknowledgedArtifacts(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, midUploadBackup := range []bool{false, true} {
			mode := "before_upload"
			if midUploadBackup {
				mode = "between_manifest_and_vector"
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Hub restore artifact A", Author: root.Account,
				})
				require.NoError(t, err)
				issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Hub restore artifact B", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				spokeA, err := spoke.Store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artA := relayBackupArtifact(t, root, spokeA)
				durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
				require.NoError(t, err)
				require.True(t, durable)

				binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				bindingUID := binding.RelayConfig.BindingUID

				var hubBackup []db.ImportRecord
				if !midUploadBackup {
					hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
					federationtest.SyncRelayMatrixNode(t, spoke)
				} else {
					// Capture the hub backup right after A's manifest is staged
					// (before A's vector upload arrives), then let A complete.
					var (
						mu       sync.Mutex
						captured bool
					)
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						root.HTTP.Config.Handler.ServeHTTP(w, r)
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
							mu.Lock()
							if !captured {
								if _, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest); errors.Is(err, db.ErrNotFound) {
									// Manifest staged, vector not yet stored.
									cur, cErr := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
									if cErr == nil && cur.ArtifactOffered > 0 && cur.ArtifactAccepted == 0 {
										hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
										captured = true
									}
								}
							}
							mu.Unlock()
						}
					}))
					t.Cleanup(proxy.Close)

					cred := spoke.Credential
					cred.HubURL = proxy.URL
					require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
					mu.Lock()
					require.True(t, captured, "proxy must capture hub backup between A's manifest and vector upload")
					mu.Unlock()
				}

				// Restore the hub backup, then retain artifact B on the spoke and sync.
				restoredRoot := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
				root.Store = restoredRoot
				root.Serve(t)

				spokeB, err := spoke.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artB := relayBackupArtifact(t, root, spokeB)
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
				require.NoError(t, err)
				require.True(t, durable)

				for range 3 {
					federationtest.SyncRelayMatrixNode(t, spoke)
				}

				gotA, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
				require.NoError(t, err, "hub must receive rewound artifact A after restore")
				require.Equal(t, artA.Digest, gotA.Digest)
				gotB, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
				require.NoError(t, err, "hub must receive artifact B after restore")
				require.Equal(t, artB.Digest, gotB.Digest)

				pending, err := spoke.Store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
				require.NoError(t, err)
				require.Empty(t, pending, "spoke must have zero pending artifact offers after convergence")
			})
		}
	}
}

func TestRelayRestoredHubArtifactSequenceReuseConvergesDownloads(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Hub seq-reuse issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Hub seq-reuse issue B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Back up the hub before producing artifact A.
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Produce artifact A on the hub and deliver it to the spoke.
			artA := relayBackupArtifact(t, root, issueA)
			durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)
			federationtest.SyncRelayMatrixNode(t, spoke)

			gotA, err := spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
			require.NoError(t, err)
			require.Equal(t, artA.Digest, gotA.Digest)

			// Restore the hub, then produce artifact B without editing issues so
			// B reuses the exact same outbox sequence that A previously occupied.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			rootB, err := root.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artB := relayBackupArtifact(t, root, rootB)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotB, err := spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
			require.NoError(t, err, "spoke must download artifact B even when restored hub reuses artifact A's sequence")
			require.Equal(t, artB.Digest, gotB.Digest)
		})
	}
}

func TestRelayInterruptedManifestUploadDetectedOnSpokeRestore(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, interveningIssue := range []bool{false, true} {
			mode := "reuse_seq_1"
			if interveningIssue {
				mode = "intervening_issue_seq_2"
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Interrupted manifest issue A", Author: root.Account,
				})
				require.NoError(t, err)
				issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Interrupted manifest issue B", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				// Back up the spoke before retaining A.
				spokeBackup := collectPreparedRelayBackupRecords(t, spoke.Store)

				spokeA, err := spoke.Store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artA := relayBackupArtifact(t, root, spokeA)
				durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
				require.NoError(t, err)
				require.True(t, durable)

				// Proxy lets A's manifest POST succeed (staging inbox[1] with
				// accepted_through=0) and drops the follow-up vector POST.
				var (
					mu          sync.Mutex
					acceptCalls int
				)
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
						raw, readErr := io.ReadAll(r.Body)
						require.NoError(t, readErr)
						if strings.Contains(string(raw), `"artifacts"`) {
							mu.Lock()
							acceptCalls++
							call := acceptCalls
							mu.Unlock()
							if call >= 2 {
								w.WriteHeader(http.StatusServiceUnavailable)
								_, _ = io.WriteString(w, "interrupted before vector upload")
								return
							}
						}
						r.Body = io.NopCloser(bytes.NewReader(raw))
					}
					root.HTTP.Config.Handler.ServeHTTP(w, r)
				}))
				t.Cleanup(proxy.Close)

				binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				cred := spoke.Credential
				cred.HubURL = proxy.URL
				require.Error(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))

				cur, err := root.Store.RelayBindingCursorState(ctx, binding.RelayConfig.BindingUID, 1)
				require.NoError(t, err)
				require.Equal(t, int64(0), cur.ArtifactAccepted, "hub accepted cursor must still be 0")
				require.Greater(t, cur.ArtifactOffered, int64(0), "hub must have staged A's manifest")

				// Restore spoke from backup before A.
				restoredSpoke := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredSpoke.ImportReplay(ctx, spokeBackup, db.ImportOptions{}))
				spoke.Store = restoredSpoke

				var extraIssue db.Issue
				if interveningIssue {
					extraIssue, _, err = spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: spoke.Project.ID, Title: "Intervening issue before B", Author: spoke.Account,
					})
					require.NoError(t, err)
				}

				spokeB, err := spoke.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artB := relayBackupArtifact(t, root, spokeB)
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
				require.NoError(t, err)
				require.True(t, durable)

				for range 3 {
					federationtest.SyncRelayMatrixNode(t, spoke)
				}

				binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.Greater(t, binding.RelayConfig.ResetEpoch, int64(1), "staged manifest on hub must trigger spoke restore catch-up")

				if interveningIssue {
					_, err = root.Store.IssueByUID(ctx, extraIssue.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
				}
				gotB, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
				require.NoError(t, err, "hub must receive artifact B after spoke restore")
				require.Equal(t, artB.Digest, gotB.Digest)

				pending, err := spoke.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
				require.NoError(t, err)
				require.Empty(t, pending, "spoke must have zero pending artifact offers after convergence")
			})
		}
	}
}

func TestRelayRestoredHubSkipsPrunedArtifactAndConvergesPurge(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, midUploadBackup := range []bool{false, true} {
			mode := "before_upload"
			if midUploadBackup {
				mode = "between_manifest_and_vector"
			}
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				issueX, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Pruned artifact issue v1", Author: root.Account,
				})
				require.NoError(t, err)
				issuePurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Unrelated issue to purge", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spoke)

				spokeX, err := spoke.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artA := relayBackupArtifact(t, root, spokeX)
				durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
				require.NoError(t, err)
				require.True(t, durable)

				binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				bindingUID := binding.RelayConfig.BindingUID

				var hubBackup []db.ImportRecord
				if !midUploadBackup {
					hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
					federationtest.SyncRelayMatrixNode(t, spoke)
				} else {
					var (
						mu       sync.Mutex
						captured bool
					)
					proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						root.HTTP.Config.Handler.ServeHTTP(w, r)
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
							mu.Lock()
							if !captured {
								if _, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest); errors.Is(err, db.ErrNotFound) {
									cur, cErr := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
									if cErr == nil && cur.ArtifactOffered > 0 && cur.ArtifactAccepted == 0 {
										hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
										captured = true
									}
								}
							}
							mu.Unlock()
						}
					}))
					t.Cleanup(proxy.Close)

					cred := spoke.Credential
					cred.HubURL = proxy.URL
					require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
					mu.Lock()
					require.True(t, captured, "proxy must capture hub backup between A's manifest and vector upload")
					mu.Unlock()
				}

				// Edit issue X on the spoke and retain replacement artifact B,
				// which prunes acknowledged artifact A's bytes from the spoke.
				newTitle := "Pruned artifact issue v2"
				editedX, _, _, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
					IssueID: spokeX.ID, Title: &newTitle, Actor: spoke.Account,
				})
				require.NoError(t, err)
				artB := relayBackupArtifact(t, root, editedX)
				require.NotEqual(t, artA.Digest, artB.Digest)
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
				require.NoError(t, err)
				require.True(t, durable)

				_, err = spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
				require.ErrorIs(t, err, db.ErrNotFound, "artifact A must be pruned after replacement B is retained")

				federationtest.SyncRelayMatrixNode(t, spoke)

				// Restore the hub backup and permanently purge the unrelated issue.
				restoredRoot := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
				root.Store = restoredRoot
				root.Serve(t)

				rootPurge, err := root.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = root.Store.PurgeIssue(rootCtx, rootPurge.ID, root.Account, new("unrelated purge after restore"))
				require.NoError(t, err)

				binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				firstErr := federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
				require.ErrorContains(t, firstErr, "lost 1 acknowledged relay edit")

				for range 4 {
					federationtest.SyncRelayMatrixNode(t, spoke)
				}

				binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.GreaterOrEqual(t, binding.RelayConfig.ResetEpoch, int64(2), "spoke must reach epoch 2 after purge")

				_, err = spoke.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound, "purged issue must disappear from spoke")

				gotB, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
				require.NoError(t, err, "restored hub must receive replacement artifact B")
				require.Equal(t, artB.Digest, gotB.Digest)

				pending, err := spoke.Store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
				require.NoError(t, err)
				require.Empty(t, pending, "spoke must have zero pending artifact offers")
			})
		}
	}
}

func TestRelayRestoredHubCapsArtifactAckToOfferedPrefix(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Capped ack issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Capped ack issue B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Retain artifact A on hub and take a backup while A is pending.
			artA := relayBackupArtifact(t, root, issueA)
			durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Retain artifact B and deliver both A and B to the spoke.
			artB := relayBackupArtifact(t, root, issueB)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)
			federationtest.SyncRelayMatrixNode(t, spoke)

			gotB, err := spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
			require.NoError(t, err)
			require.Equal(t, artB.Digest, gotB.Digest)

			// Restore hub backup (only A pending). Spoke's accepted_through is
			// at B, so its ACK must be capped to A's offered sequence.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			pending, err := root.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending, "restored hub must acknowledge its re-offered prefix A cleanly")
		})
	}
}

func TestRelayRestoredHubSkippedStagedManifestDoesNotBlockDownloads(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Skipped staged issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Skipped staged issue B", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Retain artifact A on hub and interrupt its vector download after
			// the spoke stages A's manifest (accepted=0, accepted_through=0).
			artA := relayBackupArtifact(t, root, issueA)
			durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)

			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && len(r.URL.Query()["artifact_digest"]) > 0 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "interrupted artifact download")
					return
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			cred := spoke.Credential
			cred.HubURL = proxy.URL
			require.Error(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))

			cur, err := spoke.Store.RelayBindingCursorState(ctx, binding.RelayConfig.BindingUID, 1)
			require.NoError(t, err)
			require.Equal(t, int64(0), cur.ArtifactAccepted, "accepted cursor must still be 0")
			require.Greater(t, cur.ArtifactOffered, int64(0), "spoke must have staged A's manifest")

			// Restore hub before A, create an intervening issue to skip A's
			// sequence, then offer artifact B.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			_, _, err = root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Intervening hub issue", Author: root.Account,
			})
			require.NoError(t, err)

			rootB, err := root.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artB := relayBackupArtifact(t, root, rootB)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotB, err := spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
			require.NoError(t, err, "spoke must download B after discarding skipped staged A")
			require.Equal(t, artB.Digest, gotB.Digest)

			cur, err = spoke.Store.RelayBindingCursorState(ctx, binding.RelayConfig.BindingUID, 1)
			require.NoError(t, err)
			require.Greater(t, cur.ArtifactAccepted, int64(0), "spoke accepted cursor must advance to B")

			pending, err := root.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending, "hub must have B acknowledged")
		})
	}
}

func TestRelayRestoredHubRewindDoesNotAdvancePastUnresolvedManifest(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unresolved prefix issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unresolved prefix issue B", Author: root.Account,
			})
			require.NoError(t, err)
			issueC, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unresolved prefix issue C", Author: root.Account,
			})
			require.NoError(t, err)
			issueD, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unresolved prefix issue D", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Retain A and B on root and back up before C.
			artA := relayBackupArtifact(t, root, issueA)
			durable, err := root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)
			artB := relayBackupArtifact(t, root, issueB)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Retain C on root so root offers [A, B, C].
			artC := relayBackupArtifact(t, root, issueC)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artC)
			require.NoError(t, err)
			require.True(t, durable)

			// Pre-cache B on the spoke so staging [A, B, C] records inbox
			// acceptance flags (false, true, false), then interrupt downloads.
			spokeB, err := spoke.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			spokeArtB := relayBackupArtifact(t, root, spokeB)
			require.Equal(t, artB.Digest, spokeArtB.Digest)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, spokeArtB)
			require.NoError(t, err)
			require.True(t, durable)

			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && len(r.URL.Query()["artifact_digest"]) > 0 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "interrupted artifact download")
					return
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			cred := spoke.Credential
			cred.HubURL = proxy.URL
			require.Error(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))

			cur, err := spoke.Store.RelayBindingCursorState(ctx, binding.RelayConfig.BindingUID, 1)
			require.NoError(t, err)
			require.Equal(t, int64(0), cur.ArtifactAccepted, "accepted cursor must stay 0 while A is unresolved")
			require.Greater(t, cur.ArtifactOffered, int64(0))

			// Restore hub backup (containing A and B) and replace C with D.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			rootD, err := root.Store.IssueByUID(ctx, issueD.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artD := relayBackupArtifact(t, root, rootD)
			durable, err = root.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artD)
			require.NoError(t, err)
			require.True(t, durable)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			for name, want := range map[string]string{"A": artA.Digest, "B": artB.Digest, "D": artD.Digest} {
				got, gErr := spoke.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, want)
				require.NoError(t, gErr, "spoke missing artifact %s", name)
				require.Equal(t, want, got.Digest)
			}

			pending, err := root.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending, "hub must have A, B, and D acknowledged")
		})
	}
}

func TestRelayRestoredHubPrePurgeBackupReinstallsRestoredIssue(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueKeep, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Keep across pre-purge restore", Author: root.Account,
			})
			require.NoError(t, err)
			issuePurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Purged then restored from hub backup", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Back up the hub before the purge while both issues are live in epoch 1.
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Purge issuePurge on the hub and advance both peers to epoch 2.
			_, err = root.Store.PurgeIssue(rootCtx, issuePurge.ID, root.Account, new("purge before restore"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			_, err = spoke.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "spoke must drop purged issue at epoch 2")

			// Restore the pre-purge hub backup and sync the spoke.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			for range 4 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			// Spoke must reinstall the restored issue from the replacement checkpoint.
			gotRestored, err := spoke.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "spoke must recover issue restored by pre-purge hub backup")
			require.Equal(t, issuePurge.Title, gotRestored.Title)
			_, err = spoke.Store.IssueByUID(ctx, issueKeep.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Editing the restored issue on the hub must sync cleanly without
			// triggering unknown-issue pull quarantines.
			rootRestored, err := root.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			updatedTitle := "Edited after pre-purge hub restore"
			_, _, _, err = root.Store.EditIssue(rootCtx, db.EditIssueParams{
				IssueID: rootRestored.ID, Title: &updatedTitle, Actor: root.Account,
			})
			require.NoError(t, err)

			for range 2 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotEdited, err := spoke.Store.IssueByUID(ctx, issuePurge.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, updatedTitle, gotEdited.Title)
			quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines, "editing restored issue must not quarantine pulls")
		})
	}
}

func TestRelayRestoredHubCrossEpochRewindsAcknowledgedArtifacts(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Cross-epoch artifact issue A", Author: root.Account,
			})
			require.NoError(t, err)
			issueB, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Cross-epoch artifact issue B", Author: root.Account,
			})
			require.NoError(t, err)
			issuePurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated purge advancing epoch", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Back up hub in epoch 1 before spoke uploads artifact A.
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			spokeA, err := spoke.Store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artA := relayBackupArtifact(t, root, spokeA)
			durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)
			federationtest.SyncRelayMatrixNode(t, spoke)

			gotA, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
			require.NoError(t, err)
			require.Equal(t, artA.Digest, gotA.Digest)

			// Advance both peers to epoch 2 via an unrelated purge.
			_, err = root.Store.PurgeIssue(rootCtx, issuePurge.ID, root.Account, new("advance epoch"))
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Equal(t, int64(2), binding.RelayConfig.ResetEpoch)

			// Restore hub to the epoch-1 backup (missing artifact A), sync, and
			// also upload a new artifact B.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			for range 4 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			spokeB, err := spoke.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artB := relayBackupArtifact(t, root, spokeB)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)

			for range 2 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotA, err = root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
			require.NoError(t, err, "restored hub must receive rewound epoch-1 artifact A")
			require.Equal(t, artA.Digest, gotA.Digest)
			gotB, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artB.Digest)
			require.NoError(t, err, "restored hub must also receive new artifact B")
			require.Equal(t, artB.Digest, gotB.Digest)

			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			pending, err := spoke.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestRelayRestoredMidUploadHubSettlesRevertedIssueArtifact(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			origTitle := "Revertable artifact issue v1"
			issueX, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: origTitle, Author: root.Account,
			})
			require.NoError(t, err)
			issueY, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Unrelated issue Y", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			bindingUID := binding.RelayConfig.BindingUID

			spokeX, err := spoke.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artA := relayBackupArtifact(t, root, spokeX)
			durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
			require.NoError(t, err)
			require.True(t, durable)

			// Capture a mid-upload hub backup where A's manifest is staged
			// (accepted=0) before A's bytes are retained.
			var (
				mu        sync.Mutex
				captured  bool
				hubBackup []db.ImportRecord
			)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				root.HTTP.Config.Handler.ServeHTTP(w, r)
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					mu.Lock()
					if !captured {
						if _, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest); errors.Is(err, db.ErrNotFound) {
							cur, cErr := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
							if cErr == nil && cur.ArtifactOffered > 0 && cur.ArtifactAccepted == 0 {
								hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
								captured = true
							}
						}
					}
					mu.Unlock()
				}
			}))
			t.Cleanup(proxy.Close)

			cred := spoke.Credential
			cred.HubURL = proxy.URL
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
			mu.Lock()
			require.True(t, captured, "proxy must capture mid-upload hub backup")
			mu.Unlock()

			// Edit X v1 -> v2, retain B (pruning A on spoke), and sync B.
			v2Title := "Revertable artifact issue v2"
			editedX, _, _, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeX.ID, Title: &v2Title, Actor: spoke.Account,
			})
			require.NoError(t, err)
			artB := relayBackupArtifact(t, root, editedX)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
			require.NoError(t, err)
			require.True(t, durable)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Restore the mid-upload hub backup. First sync rewinds B (skipping
			// pruned A) and reports the lost acknowledged edit.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential), "lost 1 acknowledged relay edit")

			// Revert X v2 -> v1, regenerate A's original vector, and retain an
			// unrelated artifact C for issue Y.
			revertedX, _, _, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeX.ID, Title: &origTitle, Actor: spoke.Account,
			})
			require.NoError(t, err)
			artA2 := relayBackupArtifact(t, root, revertedX)
			require.Equal(t, artA.Digest, artA2.Digest)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA2)
			require.NoError(t, err)
			require.True(t, durable)

			spokeY, err := spoke.Store.IssueByUID(ctx, issueY.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artC := relayBackupArtifact(t, root, spokeY)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artC)
			require.NoError(t, err)
			require.True(t, durable)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotA, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest)
			require.NoError(t, err, "hub must hold regenerated original vector A")
			require.Equal(t, artA.Digest, gotA.Digest)
			gotC, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artC.Digest)
			require.NoError(t, err, "hub must hold unrelated artifact C")
			require.Equal(t, artC.Digest, gotC.Digest)

			cur, err := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
			require.NoError(t, err)
			require.Equal(t, cur.ArtifactOffered, cur.ArtifactAccepted, "hub must accept through the latest offered artifact")

			pending, err := spoke.Store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending, "spoke must have zero pending artifact offers")
		})
	}
}

func TestRelayPurgedArtifactAfterEpoch2UploadDoesNotBlockSubsequentSync(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"activated_artifact", "unactivated_pending_artifact"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spokeA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a")
				spokeB := federationtest.NewRelayMatrixNode(t, backend, "spoke-b")
				federationtest.EnrollRelayMatrixReplica(t, root, spokeA, "spoke-project-a", false)
				federationtest.EnrollRelayMatrixReplica(t, root, spokeB, "spoke-project-b", false)
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, spokeB)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				seedPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Seed issue purged to create epoch 2", Author: root.Account,
				})
				require.NoError(t, err)
				issueX, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Issue X purged after restore", Author: root.Account,
				})
				require.NoError(t, err)
				issueY, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Issue Y with pending artifact", Author: root.Account,
				})
				require.NoError(t, err)
				issueZ, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Issue Z purged later", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, spokeB)

				// Purge seedPurge on root and back up hub BEFORE either spoke advances.
				_, err = root.Store.PurgeIssue(rootCtx, seedPurge.ID, root.Account, new("advance hub to epoch 2"))
				require.NoError(t, err)
				hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

				// Advance spokeA to epoch 2. In activated_artifact mode, upload
				// an acknowledged artifact for X (with zero event traffic in
				// epoch 2). In unactivated_pending_artifact mode, keep X's
				// artifact unuploaded so epoch 2 remains genuinely unactivated.
				federationtest.SyncRelayMatrixNode(t, spokeA)
				bindingA, err := spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
				require.NoError(t, err)
				require.Equal(t, int64(2), bindingA.RelayConfig.ResetEpoch)

				spokeAX, err := spokeA.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artX := relayBackupArtifact(t, root, spokeAX)
				durable, err := spokeA.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artX)
				require.NoError(t, err)
				require.True(t, durable)
				if mode == "activated_artifact" {
					federationtest.SyncRelayMatrixNode(t, spokeA)
				}

				// Restore the pre-advance hub backup, purge X, and sync spokeB first.
				restoredRoot := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
				root.Store = restoredRoot
				root.Serve(t)

				rootX, err := root.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = root.Store.PurgeIssue(rootCtx, rootX.ID, root.Account, new("purge issue X after restore"))
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spokeB)

				// Retain a pending artifact for Y on spokeA and reconnect.
				spokeAY, err := spokeA.Store.IssueByUID(ctx, issueY.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artY := relayBackupArtifact(t, root, spokeAY)
				durable, err = spokeA.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artY)
				require.NoError(t, err)
				require.True(t, durable)

				for range 3 {
					federationtest.SyncRelayMatrixNode(t, spokeA)
				}

				// Create a new hub issue, sync spokes, then purge Z; both must reach spokeA cleanly.
				afterIssue, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Hub issue created after recovery", Author: root.Account,
				})
				require.NoError(t, err)
				federationtest.SyncRelayMatrixNode(t, spokeA)
				federationtest.SyncRelayMatrixNode(t, spokeB)

				rootZ, err := root.Store.IssueByUID(ctx, issueZ.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = root.Store.PurgeIssue(rootCtx, rootZ.ID, root.Account, new("subsequent purge after recovery"))
				require.NoError(t, err)

				for range 2 {
					federationtest.SyncRelayMatrixNode(t, spokeA)
					federationtest.SyncRelayMatrixNode(t, spokeB)
				}

				_, err = spokeA.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound, "purged issue X must be absent on spokeA")
				_, err = spokeA.Store.IssueByUID(ctx, issueZ.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound, "subsequently purged issue Z must be absent on spokeA")
				_, err = spokeA.Store.IssueByUID(ctx, afterIssue.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "new hub issue must reach spokeA")

				gotY, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artY.Digest)
				require.NoError(t, err, "live pending artifact Y must arrive on hub")
				require.Equal(t, artY.Digest, gotY.Digest)

				bindingA, err = spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
				require.NoError(t, err)
				pending, err := spokeA.Store.PendingRelayDeliveries(ctx, bindingA.RelayConfig.BindingUID, db.RelayStreamArtifact, 10)
				require.NoError(t, err)
				require.Empty(t, pending, "spokeA must have zero pending artifact offers")
			})
		}
	}
}

func TestRelayRegeneratedArtifactBeyondFirstBatchAndProducerChangeConverge(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"beyond_first_batch", "different_producer"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				root := federationtest.NewRecoveryRoot(t, backend)
				spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
				federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
				federationtest.SyncRelayMatrixNode(t, spoke)

				rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
				origTitle := "Revertable artifact issue v1"
				issueX, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: origTitle, Author: root.Account,
				})
				require.NoError(t, err)
				issueY, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID, Title: "Unrelated issue Y", Author: root.Account,
				})
				require.NoError(t, err)
				var fillerUIDs []string
				if mode == "beyond_first_batch" {
					for i := range 31 {
						filler, _, fErr := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
							ProjectID: root.Project.ID, Title: fmt.Sprintf("Intervening artifact issue %02d", i+1), Author: root.Account,
						})
						require.NoError(t, fErr)
						fillerUIDs = append(fillerUIDs, filler.UID)
					}
				}
				federationtest.SyncRelayMatrixNode(t, spoke)

				binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				bindingUID := binding.RelayConfig.BindingUID

				spokeX, err := spoke.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artA := relayBackupArtifact(t, root, spokeX)
				durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA)
				require.NoError(t, err)
				require.True(t, durable)

				// Capture a mid-upload hub backup where A's manifest is staged
				// (accepted=0) before A's bytes are retained.
				var (
					mu        sync.Mutex
					captured  bool
					hubBackup []db.ImportRecord
				)
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					root.HTTP.Config.Handler.ServeHTTP(w, r)
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
						mu.Lock()
						if !captured {
							if _, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA.Digest); errors.Is(err, db.ErrNotFound) {
								cur, cErr := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
								if cErr == nil && cur.ArtifactOffered > 0 && cur.ArtifactAccepted == 0 {
									hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
									captured = true
								}
							}
						}
						mu.Unlock()
					}
				}))
				t.Cleanup(proxy.Close)

				cred := spoke.Credential
				cred.HubURL = proxy.URL
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
				mu.Lock()
				require.True(t, captured, "proxy must capture mid-upload hub backup")
				mu.Unlock()

				// Edit X v1 -> v2, retain B (pruning A on spoke), and sync B.
				v2Title := "Revertable artifact issue v2"
				editedX, _, _, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
					IssueID: spokeX.ID, Title: &v2Title, Actor: spoke.Account,
				})
				require.NoError(t, err)
				artB := relayBackupArtifact(t, root, editedX)
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artB)
				require.NoError(t, err)
				require.True(t, durable)
				federationtest.SyncRelayMatrixNode(t, spoke)

				// Restore mid-upload hub backup and rewind spoke past pruned A.
				restoredRoot := newRelayBackupRestoreStore(t, backend)
				require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
				root.Store = restoredRoot
				root.Serve(t)

				binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.ErrorContains(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential), "lost 1 acknowledged relay edit")

				// In beyond_first_batch mode, enqueue 31 intervening offers so
				// regenerated A becomes offer 33 (past the 32-offer batch limit).
				for _, uid := range fillerUIDs {
					fillerIssue, fErr := spoke.Store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
					require.NoError(t, fErr)
					fillerArt := relayBackupArtifact(t, root, fillerIssue)
					durable, fErr = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, fillerArt)
					require.NoError(t, fErr)
					require.True(t, durable)
				}

				// Revert X v2 -> v1 and retain regenerated A (using spoke as
				// producer in different_producer mode so digest differs from
				// the staged offer 1 digest).
				revertedX, _, _, err := spoke.Store.EditIssue(ctx, db.EditIssueParams{
					IssueID: spokeX.ID, Title: &origTitle, Actor: spoke.Account,
				})
				require.NoError(t, err)
				artA2 := relayBackupArtifact(t, root, revertedX)
				if mode == "different_producer" {
					artA2 = relayBackupArtifact(t, spoke, revertedX)
					require.NotEqual(t, artA.Digest, artA2.Digest)
				} else {
					require.Equal(t, artA.Digest, artA2.Digest)
				}
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artA2)
				require.NoError(t, err)
				require.True(t, durable)

				spokeY, err := spoke.Store.IssueByUID(ctx, issueY.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				artC := relayBackupArtifact(t, root, spokeY)
				durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artC)
				require.NoError(t, err)
				require.True(t, durable)

				for range 4 {
					federationtest.SyncRelayMatrixNode(t, spoke)
				}

				gotA2, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artA2.Digest)
				require.NoError(t, err, "hub must hold regenerated artifact A")
				require.Equal(t, artA2.Digest, gotA2.Digest)
				gotC, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artC.Digest)
				require.NoError(t, err, "hub must hold unrelated artifact C")
				require.Equal(t, artC.Digest, gotC.Digest)

				cur, err := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
				require.NoError(t, err)
				require.Equal(t, cur.ArtifactOffered, cur.ArtifactAccepted, "hub must accept through the latest offered artifact")

				pending, err := spoke.Store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 50)
				require.NoError(t, err)
				require.Empty(t, pending, "spoke must have zero pending artifact offers")
			})
		}
	}
}

func TestRelayUnactivatedEpochSupersedeDropsRolledBackRootIssues(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spokeA := federationtest.NewRelayMatrixNode(t, backend, "spoke-a")
			spokeB := federationtest.NewRelayMatrixNode(t, backend, "spoke-b")
			federationtest.EnrollRelayMatrixReplica(t, root, spokeA, "spoke-project-a", false)
			federationtest.EnrollRelayMatrixReplica(t, root, spokeB, "spoke-project-b", false)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			seedPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Seed issue purged for epoch 2", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			// Purge seed issue on root and back up hub BEFORE either spoke advances.
			_, err = root.Store.PurgeIssue(rootCtx, seedPurge.ID, root.Account, new("advance hub to epoch 2"))
			require.NoError(t, err)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Create seven root-authored issues after the backup.
			rolledBack := make([]db.Issue, 0, 7)
			for i := range 7 {
				issue, _, cErr := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
					ProjectID: root.Project.ID,
					Title:     fmt.Sprintf("Rolled-back root issue %d", i+1),
					Author:    root.Account,
				})
				require.NoError(t, cErr)
				rolledBack = append(rolledBack, issue)
			}

			// Sync spokeB normally so it activates epoch 2 with the seven issues.
			federationtest.SyncRelayMatrixNode(t, spokeB)

			// Interrupt spokeA right after installing epoch 2, before epoch 2
			// activation (OfferRelayDeliveries with epoch=2).
			var blockedActivation atomic.Bool
			interruptProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/relay") && r.URL.Query().Get("epoch") == "2" {
					blockedActivation.Store(true)
					http.Error(w, "activation interrupted", http.StatusServiceUnavailable)
					return
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(interruptProxy.Close)

			bindingA, err := spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			credA := spokeA.Credential
			credA.HubURL = interruptProxy.URL
			require.Error(t, federation.SyncFederationOnce(ctx, spokeA.Store, bindingA, credA))
			require.True(t, blockedActivation.Load(), "proxy must interrupt spokeA epoch-2 activation")

			bindingA, err = spokeA.Store.FederationBindingByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			require.Equal(t, int64(2), bindingA.RelayConfig.ResetEpoch)
			for _, issue := range rolledBack {
				_, err = spokeA.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "spokeA must hold rolled-back issue before restore")
			}

			// Restore the pre-issues hub backup and sync spokeB first so root
			// advances to an empty epoch-3 checkpoint.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spokeB)
			}

			// Sync spokeA; it must supersede its unactivated epoch-2 checkpoint
			// and drop all seven rolled-back root issues.
			for range 4 {
				federationtest.SyncRelayMatrixNode(t, spokeA)
			}

			for _, issue := range rolledBack {
				_, err = spokeA.Store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound, "rolled-back root issue %s must not survive epoch replacement", issue.Title)
			}
			quarantines, err := spokeA.Store.ActiveFederationQuarantinesByProject(ctx, spokeA.Project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)

			// Verify ordinary post-recovery writes still converge cleanly.
			afterIssue, _, err := spokeA.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spokeA.Project.ID, Title: "Post-recovery spokeA issue", Author: spokeA.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spokeA)
			federationtest.SyncRelayMatrixNode(t, spokeB)

			_, err = root.Store.IssueByUID(ctx, afterIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spokeB.Store.IssueByUID(ctx, afterIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestRelayHubRestoreBetweenHandshakeAndArtifactUploadRecoversBothArtifacts(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueX, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Mid-sync restore artifact X", Author: root.Account,
			})
			require.NoError(t, err)
			issueY, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Mid-sync restore artifact Y", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			bindingUID := binding.RelayConfig.BindingUID

			spokeX, err := spoke.Store.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artX := relayBackupArtifact(t, root, spokeX)
			durable, err := spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artX)
			require.NoError(t, err)
			require.True(t, durable)

			// Capture a hub backup where X is staged (accepted=0, accepted_through=0)
			// before X's vector finishes uploading.
			var (
				mu        sync.Mutex
				captured  bool
				hubBackup []db.ImportRecord
			)
			captureProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				root.HTTP.Config.Handler.ServeHTTP(w, r)
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					mu.Lock()
					if !captured {
						if _, sErr := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artX.Digest); errors.Is(sErr, db.ErrNotFound) {
							cur, cErr := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
							if cErr == nil && cur.ArtifactOffered > 0 && cur.ArtifactAccepted == 0 {
								hubBackup = collectPreparedRelayBackupRecords(t, root.Store)
								captured = true
							}
						}
					}
					mu.Unlock()
				}
			}))
			t.Cleanup(captureProxy.Close)

			cred := spoke.Credential
			cred.HubURL = captureProxy.URL
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred))
			mu.Lock()
			require.True(t, captured, "proxy must capture hub backup with artifact X staged")
			mu.Unlock()

			// X is now durable and acknowledged on spoke; queue artifact Y.
			_, err = root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artX.Digest)
			require.NoError(t, err)
			spokeY, err := spoke.Store.IssueByUID(ctx, issueY.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			artY := relayBackupArtifact(t, root, spokeY)
			durable, err = spoke.Store.(db.EmbeddingArtifactStorage).RetainEmbeddingArtifact(ctx, artY)
			require.NoError(t, err)
			require.True(t, durable)

			// Prepare the restored hub store in advance so the proxy can swap it
			// cleanly between the handshake and Y's artifact upload.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))

			var (
				swapMu  sync.Mutex
				swapped bool
			)
			midSyncProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/relay:accept") {
					body, rErr := io.ReadAll(r.Body)
					require.NoError(t, rErr)
					r.Body = io.NopCloser(bytes.NewReader(body))
					decoded := decodeArtifactWire(t, body, r.Header.Get("Content-Encoding"))
					var batch db.RelayBatch
					if json.Unmarshal(decoded, &batch) == nil && batch.Stream == db.RelayStreamArtifact {
						swapMu.Lock()
						if !swapped {
							root.Store = restoredRoot
							root.Serve(t)
							swapped = true
						}
						swapMu.Unlock()
					}
				}
				root.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(midSyncProxy.Close)

			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			cred = spoke.Credential
			cred.HubURL = midSyncProxy.URL
			require.Error(t, federation.SyncFederationOnce(ctx, spoke.Store, binding, cred), "mid-sync hub restore must reject Y upload with stale After cursor")
			swapMu.Lock()
			require.True(t, swapped, "proxy must swap hub store between handshake and Y upload")
			swapMu.Unlock()

			// Subsequent syncs must rewind X and upload both X and Y cleanly.
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, spoke)
			}

			gotX, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artX.Digest)
			require.NoError(t, err, "hub must recover artifact X after mid-sync restore")
			require.Equal(t, artX.Digest, gotX.Digest)
			gotY, err := root.Store.(db.EmbeddingArtifactStorage).StoredEmbeddingArtifact(ctx, root.Project.UID, artY.Digest)
			require.NoError(t, err, "hub must hold artifact Y")
			require.Equal(t, artY.Digest, gotY.Digest)

			cur, err := root.Store.RelayBindingCursorState(ctx, bindingUID, 1)
			require.NoError(t, err)
			require.Equal(t, cur.ArtifactOffered, cur.ArtifactAccepted, "hub must accept through the latest offered artifact")

			pending, err := spoke.Store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamArtifact, 10)
			require.NoError(t, err)
			require.Empty(t, pending, "spoke must have zero pending artifact offers")
		})
	}
}

// TestRelayRootRestoreBeforePurgeWithOfflineSibling verifies that when a root
// hub restores a pre-purge backup that also drops a sibling spoke's edit, a
// higher-epoch spoke syncing while the sibling stays offline still recovers the
// resurrected task, preserves the offline sibling's edit, survives subsequent
// hub edits and a second purge without pull quarantine, and fully converges
// once the sibling reconnects.
func TestRelayRootRestoreBeforePurgeWithOfflineSibling(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			a := federationtest.NewRelayMatrixNode(t, backend, "spoke-author")
			b := federationtest.NewRelayMatrixNode(t, backend, "spoke-observer")
			federationtest.EnrollRelayMatrixReplica(t, root, a, "spoke-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, b, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, a)
			federationtest.SyncRelayMatrixNode(t, b)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			purged, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "purged then restored", Author: root.Account,
			})
			require.NoError(t, err)
			secondPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "purged later while sibling offline", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, a)
			federationtest.SyncRelayMatrixNode(t, b)

			backup := collectPreparedRelayBackupRecords(t, root.Store)

			_, err = root.Store.PurgeIssue(rootCtx, purged.ID, root.Account, new("purge before restore"))
			require.NoError(t, err)
			// Sync a first (installedRootEpoch=2) then b (installedRootEpoch=3).
			federationtest.SyncRelayMatrixNode(t, a)
			federationtest.SyncRelayMatrixNode(t, b)
			metaA, err := a.Store.RelayCheckpointMetadata(ctx, root.Project.UID)
			require.NoError(t, err)
			metaB, err := b.Store.RelayCheckpointMetadata(ctx, root.Project.UID)
			require.NoError(t, err)
			require.Greater(t, metaB.InstalledRootEpoch, metaA.InstalledRootEpoch)

			siblingEdit, siblingEvent, err := a.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: a.Project.ID, Title: "sibling edit after backup", Author: a.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, a)
			federationtest.SyncRelayMatrixNode(t, b)

			// Restore root to pre-purge backup; keep a offline while b syncs.
			restored := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restored.ImportReplay(ctx, backup, db.ImportOptions{}))
			root.Store = restored
			root.Serve(t)

			for range 3 {
				federationtest.SyncRelayMatrixNode(t, b)
			}

			// b must recover the resurrected task and preserve offline a's edit.
			gotPurged, err := b.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "higher-epoch spoke must recover resurrected purged task")
			require.Equal(t, "purged then restored", gotPurged.Title)
			gotSibling, err := b.Store.IssueByUID(ctx, siblingEdit.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "higher-epoch spoke must preserve offline sibling edit")
			require.Equal(t, "sibling edit after backup", gotSibling.Title)
			witnessKey := db.DisplacedRelayReceiptKey(root.Project.UID, siblingEvent.UID)
			require.NotEmpty(t, relayRestoreMeta(t, b.Store, witnessKey), "displaced witness must remain until sibling reconnects")

			// A second purge on the hub while a is still offline (before any new
			// hub writes queue into a's outbox) must also succeed without
			// blocking on b's preserved displaced sibling edit.
			rootSecond, err := root.Store.IssueByUID(ctx, secondPurge.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = root.Store.PurgeIssue(rootCtx, rootSecond.ID, root.Account, new("second purge while offline"))
			require.NoError(t, err)
			for range 2 {
				federationtest.SyncRelayMatrixNode(t, b)
			}
			_, err = b.Store.IssueByUID(ctx, secondPurge.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound, "second purge must take effect on b")
			gotSibling, err = b.Store.IssueByUID(ctx, siblingEdit.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "offline sibling edit must still survive second purge reset")
			require.Equal(t, "sibling edit after backup", gotSibling.Title)
			qs, err := b.Store.ActiveFederationQuarantinesByProject(ctx, b.Project.ID)
			require.NoError(t, err)
			require.Empty(t, qs)

			// Editing the resurrected task on the hub must pull cleanly without quarantine.
			rootPurged, err := root.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			editedTitle := "edited after restore"
			_, _, _, err = root.Store.EditIssue(rootCtx, db.EditIssueParams{
				IssueID: rootPurged.ID, Title: &editedTitle, Actor: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, b)

			gotPurged, err = b.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, editedTitle, gotPurged.Title)
			qs, err = b.Store.ActiveFederationQuarantinesByProject(ctx, b.Project.ID)
			require.NoError(t, err)
			require.Empty(t, qs)

			// Once a reconnects, root, a, and b must fully converge and clear the witness.
			aBinding, err := a.Store.FederationBindingByProject(ctx, a.Project.ID)
			require.NoError(t, err)
			require.ErrorContains(t, federation.SyncFederationOnce(ctx, a.Store, aBinding, a.Credential), "root hub lost")
			for range 3 {
				federationtest.SyncRelayMatrixNode(t, a)
				federationtest.SyncRelayMatrixNode(t, b)
			}

			for name, node := range map[string]*federationtest.RelayMatrixNode{"root": root, "a": a, "b": b} {
				got, err := node.Store.IssueByUID(ctx, purged.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "%s missing restored issue", name)
				require.Equal(t, editedTitle, got.Title, "%s stale restored issue title", name)

				gotSib, err := node.Store.IssueByUID(ctx, siblingEdit.UID, db.IncludeDeletedNo)
				require.NoError(t, err, "%s missing sibling issue", name)
				require.Equal(t, "sibling edit after backup", gotSib.Title)

				_, err = node.Store.IssueByUID(ctx, secondPurge.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound, "%s still has second purged issue", name)

				proof, err := node.Store.EntityAttribution(ctx, root.Project.UID, "issue", siblingEdit.UID)
				require.NoError(t, err, "%s missing sibling attribution", name)
				require.Equal(t, a.Account, proof.SourceActor)

				qs, err := node.Store.ActiveFederationQuarantinesByProject(ctx, node.Project.ID)
				require.NoError(t, err)
				require.Empty(t, qs, "%s has active quarantine", name)
			}
			require.Empty(t, relayRestoreMeta(t, b.Store, witnessKey), "displaced witness must clear once sibling syncs")
		})
	}
}
