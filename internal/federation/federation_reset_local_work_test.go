package federation

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestSyncFederationResetKeepsLocalWorkAfterQuarantineSkip(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)

			hubPurged, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "to purge", Author: "worker"})
			require.NoError(t, err)
			hubShared, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "shared", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t))

			localPurged, err := spoke.store.IssueByUID(ctx, hubPurged.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			localShared, err := spoke.store.IssueByUID(ctx, hubShared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Hub purges one task while the spoke works offline.
			_, err = hub.DB.PurgeIssue(ctx, hubPurged.ID, "hub-admin", nil)
			require.NoError(t, err)

			// Spoke comments on the purged task, creates a task coupled to that
			// comment by a reply (so both land in the same quarantine group),
			// creates an unrelated task, and comments on the surviving shared task.
			purgedComment, _, err := spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: localPurged.ID, Author: "worker", Body: "note on purged",
			})
			require.NoError(t, err)
			coupled, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.project.ID, Title: "coupled local task", Author: "worker",
			})
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: coupled.ID, Author: "worker", Body: "coupled note",
				ReplyToUID: purgedComment.UID, ReplyKind: "reply",
			})
			require.NoError(t, err)
			unrelated, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.project.ID, Title: "unrelated local task", Author: "worker",
			})
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: localShared.ID, Author: "worker", Body: "shared note",
			})
			require.NoError(t, err)

			// First sync pushes the unrelated work, quarantines the refused
			// group, and refuses to reset while the quarantine is active.
			err = spoke.sync(t)
			require.ErrorIs(t, err, db.ErrFederationResetBlockedByQuarantine)
			_, err = hub.DB.IssueByUID(ctx, unrelated.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			quarantines, err := spoke.store.ActiveFederationQuarantinesByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			_, err = spoke.store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{
				ID: quarantines[0].ID, ProjectID: spoke.project.ID, Actor: "operator", Reason: "purged on hub",
			})
			require.NoError(t, err)

			// Next sync resets the spoke from the hub's purge baseline while
			// keeping the skipped local task and shared-task comment intact.
			require.NoError(t, spoke.sync(t))

			_, err = spoke.store.IssueByUID(ctx, hubPurged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			gotCoupled, err := spoke.store.IssueByUID(ctx, coupled.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "coupled local task", gotCoupled.Title)
			coupledComments, err := spoke.store.CommentsByIssue(ctx, gotCoupled.ID)
			require.NoError(t, err)
			require.Len(t, coupledComments, 1)
			require.Equal(t, "coupled note", coupledComments[0].Body)
			_, err = hub.DB.IssueByUID(ctx, coupled.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			gotShared, err := spoke.store.IssueByUID(ctx, hubShared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			sharedComments, err := spoke.store.CommentsByIssue(ctx, gotShared.ID)
			require.NoError(t, err)
			require.Len(t, sharedComments, 1)
			require.Equal(t, "shared note", sharedComments[0].Body)
		})
	}
}

func TestSyncFederationResetKeepsLocalWorkAfterReadOnlyRejoin(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)

			hubPurged, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "to purge", Author: "worker"})
			require.NoError(t, err)
			hubShared, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "shared", Author: "worker"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t))

			localPurged, err := spoke.store.IssueByUID(ctx, hubPurged.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			localShared, err := spoke.store.IssueByUID(ctx, hubShared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)

			// Spoke creates offline work, leaves, and rejoins read-only.
			offline, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.project.ID, Title: "offline task", Author: "worker",
			})
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: offline.ID, Author: "worker", Body: "offline note",
			})
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: localPurged.ID, Author: "worker", Body: "note on purged",
			})
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: localShared.ID, Author: "worker", Body: "shared note",
			})
			require.NoError(t, err)

			oldBinding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			_, err = spoke.store.LeaveFederationReplica(ctx, spoke.project.ID)
			require.NoError(t, err)
			_, err = spoke.store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:     spoke.project.ID,
				Role:          db.FederationRoleSpoke,
				HubURL:        oldBinding.HubURL,
				HubProjectID:  oldBinding.HubProjectID,
				HubProjectUID: oldBinding.HubProjectUID,
				Actor:         oldBinding.Actor,
				Enabled:       true,
				PushEnabled:   false,
			})
			require.NoError(t, err)

			// Hub purges a task and triggers a reset on the read-only spoke's next pull.
			_, err = hub.DB.PurgeIssue(ctx, hubPurged.ID, "hub-admin", nil)
			require.NoError(t, err)

			require.NoError(t, spoke.sync(t))

			_, err = spoke.store.IssueByUID(ctx, hubPurged.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)

			gotOffline, err := spoke.store.IssueByUID(ctx, offline.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "offline task", gotOffline.Title)
			offlineComments, err := spoke.store.CommentsByIssue(ctx, gotOffline.ID)
			require.NoError(t, err)
			require.Len(t, offlineComments, 1)
			require.Equal(t, "offline note", offlineComments[0].Body)

			gotShared, err := spoke.store.IssueByUID(ctx, hubShared.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			sharedComments, err := spoke.store.CommentsByIssue(ctx, gotShared.ID)
			require.NoError(t, err)
			require.Len(t, sharedComments, 1)
			require.Equal(t, "shared note", sharedComments[0].Body)

			// Enabling push later delivers the held offline task and shared-task
			// comment to the hub while the held comment on the purged task
			// quarantines cleanly without blocking them.
			_, err = spoke.store.EnableFederationPush(ctx, spoke.project.ID, 0)
			require.NoError(t, err)
			err = spoke.sync(t)
			require.ErrorContains(t, err, "federation push quarantined")
			require.ErrorContains(t, err, "references unknown issue")
			quarantines, err := spoke.store.ActiveFederationQuarantinesByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Len(t, quarantines, 1)
			require.Contains(t, quarantines[0].Error, "references unknown issue")

			hubOffline, err := hub.DB.IssueByUID(ctx, offline.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "offline task", hubOffline.Title)
			hubOfflineComments, err := hub.DB.CommentsByIssue(ctx, hubOffline.ID)
			require.NoError(t, err)
			require.Len(t, hubOfflineComments, 1)
			require.Equal(t, "offline note", hubOfflineComments[0].Body)

			hubSharedComments, err := hub.DB.CommentsByIssue(ctx, hubShared.ID)
			require.NoError(t, err)
			require.Len(t, hubSharedComments, 1)
			require.Equal(t, "shared note", hubSharedComments[0].Body)
		})
	}
}
