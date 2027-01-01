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

				quarantines, err := spoke.Store.ActiveFederationQuarantinesByProject(ctx, spoke.Project.ID)
				require.NoError(t, err)
				require.Empty(t, quarantines)
			})
		}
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

			// Retrying re-enqueues the held event back onto the relay outbox.
			_, err = spoke.Store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
				ID:        quarantines[0].ID,
				ProjectID: spoke.Project.ID,
				Actor:     spoke.Account,
				Reason:    "retry check",
			})
			require.NoError(t, err)
			pending, err := spoke.Store.PendingRelayDeliveries(ctx, binding.RelayConfig.BindingUID, db.RelayStreamEvent, 100)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, commentEv.UID, pending[0].SourceUID)
		})
	}
}
