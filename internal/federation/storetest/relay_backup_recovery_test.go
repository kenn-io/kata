package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"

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

func TestRelayPushQuarantineIsolatesMissingTaskAndContinuesOtherTasks(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			hubBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Hub creates task X after backup; spoke receives X.
			vanished, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID,
				Title:     "Task lost in hub restore",
				Author:    root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Restore hub to before vanished existed.
			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, hubBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			// Spoke comments on the vanished task AND creates an unrelated healthy task.
			spokeVanished, err := spoke.Store.IssueByUID(ctx, vanished.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, commentEv, err := spoke.Store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: spokeVanished.ID,
				Author:  spoke.Account,
				Body:    "Comment on task that hub lost",
			})
			require.NoError(t, err)
			healthyFirst, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Unrelated healthy spoke task",
				Author:    spoke.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			require.ErrorContains(t, err, spokeVanished.ShortID)
			require.ErrorContains(t, err, vanished.Title)

			// Healthy task reached the hub while only the vanished task's comment is quarantined.
			gotFirst, err := root.Store.IssueByUID(ctx, healthyFirst.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, healthyFirst.Title, gotFirst.Title)

			quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			require.Equal(t, db.FederationQuarantineDirectionPush, quarantines[0].Direction)
			require.Equal(t, []string{commentEv.UID}, quarantines[0].EventUIDs)
			require.Contains(t, quarantines[0].Error, spokeVanished.ShortID)

			status, err := spoke.Store.FederationSyncStatusByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, spokeVanished.ShortID)

			// Later healthy tasks keep syncing in both directions while the vanished task stays held.
			healthySecond, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Second healthy spoke task",
				Author:    spoke.Account,
			})
			require.NoError(t, err)
			hubFresh, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID,
				Title:     "Fresh hub task during hold",
				Author:    root.Account,
			})
			require.NoError(t, err)

			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			require.ErrorContains(t, err, spokeVanished.ShortID)

			_, err = root.Store.IssueByUID(ctx, healthySecond.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.Store.IssueByUID(ctx, hubFresh.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Legacy skip remains unsupported on relay bindings.
			_, err = spoke.Store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{
				ID:        quarantines[0].ID,
				ProjectID: spoke.Project.ID,
				Actor:     spoke.Account,
				Reason:    "skip check",
			})
			require.ErrorIs(t, err, db.ErrRelayQuarantineSkipUnsupported)

			// Held push quarantine remains visible to pending stats and blocks ordinary disconnect.
			pendingCount, _, err := spoke.Store.PendingFederationPushStats(ctx, spoke.Project.ID, spoke.Store.InstanceUID(), 0)
			require.NoError(t, err)
			require.GreaterOrEqual(t, pendingCount, int64(1))
			require.ErrorIs(t, spoke.Store.(db.RelayDisconnectFenceStore).FenceRelayDisconnect(ctx, spoke.Project.ID), db.ErrFederationResetBlockedByPendingPush)

			// Follow-up comment on held task merges into quarantine instead of disappearing.
			_, followupCommentEv, err := spoke.Store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: spokeVanished.ID,
				Author:  spoke.Account,
				Body:    "Second comment on vanished task",
			})
			require.NoError(t, err)
			healthyThird, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Third healthy spoke task",
				Author:    spoke.Account,
			})
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = root.Store.IssueByUID(ctx, healthyThird.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			quarantines, err = spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			require.Contains(t, quarantines[0].EventUIDs, commentEv.UID)
			require.Contains(t, quarantines[0].EventUIDs, followupCommentEv.UID)

			// An unrelated hub purge advances epoch without stalling unrelated tasks.
			toPurge, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID,
				Title:     "Purged while another task is held",
				Author:    root.Account,
			})
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = root.Store.PurgeIssue(rootCtx, toPurge.ID, root.Account, new("unrelated purge"))
			require.NoError(t, err)
			healthyFourth, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Healthy task after unrelated purge",
				Author:    spoke.Account,
			})
			require.NoError(t, err)
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = root.Store.IssueByUID(ctx, healthyFourth.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Even AFTER the unrelated purge replaced local events (removing the held
			// source events from events), subsequent syncs must keep healthy tasks flowing
			// rather than falling back to legacy project-wide quarantine.
			healthyFifth, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Healthy task after reset history replacement",
				Author:    spoke.Account,
			})
			require.NoError(t, err)
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = root.Store.IssueByUID(ctx, healthyFifth.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Retrying re-enqueues ALL held events back onto the relay outbox in the active epoch.
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			_, err = spoke.Store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
				ID:        quarantines[0].ID,
				ProjectID: spoke.Project.ID,
				Actor:     spoke.Account,
				Reason:    "retry check",
			})
			require.NoError(t, err)
			pending, err := spoke.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
			require.NoError(t, err)
			require.Len(t, pending, 2)
			require.Equal(t, []string{commentEv.UID, followupCommentEv.UID}, []string{pending[0].SourceUID, pending[1].SourceUID})

			// If the retried events are STILL refused after the unrelated purge
			// removed their local events rows, re-isolation must decode their
			// retained envelopes and deliver concurrent healthy edits without
			// falling back to project-wide quarantine.
			healthySixth, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.Project.ID,
				Title:     "Healthy task during unsuccessful retry after purge",
				Author:    spoke.Account,
			})
			require.NoError(t, err)
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = root.Store.IssueByUID(ctx, healthySixth.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Back up the spoke while it holds that active push quarantine, advance
			// root with a healthy edit, restore the spoke backup, and confirm
			// automatic catch-up delivers the missed root edit despite the held push quarantine.
			quarantinedBackup := collectPreparedRelayBackupRecords(t, spoke.Store)
			missedWhileHeld, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID,
				Title:     "Root task missed by restored quarantined spoke",
				Author:    root.Account,
			})
			require.NoError(t, err)
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = spoke.Store.IssueByUID(ctx, missedWhileHeld.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			restoredQuarantined := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredQuarantined.ImportReplay(ctx, quarantinedBackup, db.ImportOptions{}))
			spoke.Store = restoredQuarantined
			spoke.Serve(t)
			binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
			_, err = spoke.Store.IssueByUID(ctx, missedWhileHeld.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "restored spoke with held push quarantine must catch up healthy hub edits")
		})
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

func TestRelayPushQuarantineKeepsInterleavedSubjectAtomic(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			shared, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{
				ProjectID: root.Project.ID, Title: "Shared task", Author: root.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			// Back up root while shared exists and vanished does not.
			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			vanished, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: author.Project.ID, Title: "Vanished author task", Author: author.Account,
			})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			spokeShared, err := spoke.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			spokeVanished, err := spoke.Store.IssueByUID(ctx, vanished.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Interleave healthy edits on shared around a refused comment on vanished:
			// Edit 1 (shared) -> Comment (vanished) -> Edit 2 (shared).
			title1 := "Shared title step 1"
			_, _, _, err = spoke.Store.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeShared.ID, Title: &title1, Actor: spoke.Account,
			})
			require.NoError(t, err)
			_, badCommentEv, err := spoke.Store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: spokeVanished.ID, Author: spoke.Account, Body: "Comment on vanished task",
			})
			require.NoError(t, err)
			title2 := "Shared title step 2"
			_, _, _, err = spoke.Store.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeShared.ID, Title: &title2, Actor: spoke.Account,
			})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
			require.ErrorIs(t, err, db.ErrFederationPushQuarantined)

			gotShared, err := root.Store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, title2, gotShared.Title)

			quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			require.Equal(t, []string{badCommentEv.UID}, quarantines[0].EventUIDs)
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

func TestRelayPushQuarantineInterleavedABACBDEFDeliversAllHealthyAndSingleHoldAllowsReset(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			root := federationtest.NewRecoveryRoot(t, backend)
			author := federationtest.NewRelayMatrixNode(t, backend, "author-member")
			spoke := federationtest.NewRelayMatrixNode(t, backend, "spoke-member")
			federationtest.EnrollRelayMatrixReplica(t, root, author, "author-project", false)
			federationtest.EnrollRelayMatrixReplica(t, root, spoke, "spoke-project", false)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootCtx := db.WithRootAttribution(ctx, root.Signer, root.Account)
			issueA, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Task A", Author: root.Account})
			require.NoError(t, err)
			issueC, _, err := root.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Task C", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			rootBackup := collectPreparedRelayBackupRecords(t, root.Store)

			// Task B exists only after root backup (authored by sibling so root-only rollback doesn't clear it).
			issueB, _, err := author.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: author.Project.ID, Title: "Task B vanished", Author: author.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, author)
			federationtest.SyncRelayMatrixNode(t, spoke)

			restoredRoot := newRelayBackupRestoreStore(t, backend)
			require.NoError(t, restoredRoot.ImportReplay(ctx, rootBackup, db.ImportOptions{}))
			root.Store = restoredRoot
			root.Serve(t)

			spokeA, err := spoke.Store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			spokeB, err := spoke.Store.IssueByUID(ctx, issueB.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			spokeC, err := spoke.Store.IssueByUID(ctx, issueC.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Exact A B A C B D E F interleaving where B is refused.
			_, _, err = spoke.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: spokeA.ID, Author: spoke.Account, Body: "A1"})
			require.NoError(t, err)
			_, _, err = spoke.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: spokeB.ID, Author: spoke.Account, Body: "B1"})
			require.NoError(t, err)
			_, _, err = spoke.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: spokeA.ID, Author: spoke.Account, Body: "A2"})
			require.NoError(t, err)
			_, _, err = spoke.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: spokeC.ID, Author: spoke.Account, Body: "C1 must not be skipped"})
			require.NoError(t, err)
			_, _, err = spoke.Store.CreateComment(ctx, db.CreateCommentParams{IssueID: spokeB.ID, Author: spoke.Account, Body: "B2"})
			require.NoError(t, err)
			issueD, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.Project.ID, Title: "Task D", Author: spoke.Account})
			require.NoError(t, err)
			issueE, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.Project.ID, Title: "Task E", Author: spoke.Account})
			require.NoError(t, err)
			issueF, _, err := spoke.Store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.Project.ID, Title: "Task F", Author: spoke.Account})
			require.NoError(t, err)

			binding, err := spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
			require.NoError(t, err)
			for range 3 {
				err = federation.SyncFederationOnce(ctx, spoke.Store, binding, spoke.Credential)
				require.ErrorIs(t, err, db.ErrFederationPushQuarantined)
				binding, err = spoke.Store.FederationBindingByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
			}

			// Verify C's comment and D, E, F all arrived on root!
			rootC, err := root.Store.IssueByUID(ctx, issueC.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			cComments, err := root.Store.CommentsByIssue(ctx, rootC.ID)
			require.NoError(t, err)
			require.Len(t, cComments, 1)
			require.Equal(t, "C1 must not be skipped", cComments[0].Body)
			for _, u := range []string{issueD.UID, issueE.UID, issueF.UID} {
				_, err = root.Store.IssueByUID(ctx, u, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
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
