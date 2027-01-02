package federationtest

import (
	"encoding/json/jsontext"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A hub purge resets every spoke. The reset must rebuild work that never
// reached the hub, and must not bring back a task the hub had.
func checkFederationResetKeepsLocalWork(t *testing.T, store db.Storage) error {
	for _, skipped := range []bool{true, false} {
		t.Run(map[bool]string{true: "after a quarantine skip", false: "after a read-only rejoin"}[skipped], func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, map[bool]string{true: "reset-after-skip", false: "reset-read-only"}[skipped])
			require.NoError(t, err)
			bindRejoinSpokes(t, store, project)
			purged, shared := createHubIssue(t, store, project), createHubIssue(t, store, project)
			accepted, _, sent := createLocalWork(t, store, project)
			require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, sent.ID))
			if !skipped {
				_, err = store.LeaveFederationReplica(ctx, project.ID)
				require.NoError(t, err)
			}
			local, localCreated, localComment := createLocalWork(t, store, project)
			purgedComment := createLocalComment(t, store, purged)
			sharedComment := createLocalComment(t, store, shared)
			if skipped {
				_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: shared.ID, Title: new("skipped title"), Actor: "new-actor"})
				require.NoError(t, err)
				skipFederationPush(t, store, project, localCreated, localComment, purgedComment, sharedComment, *edit)
				binding, err := store.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
			} else {
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true})
				require.NoError(t, err)
				require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
			}
			requireLocalWork(t, store, local)
			pullHubSnapshot(t, store, project, shared)
			requireLocalWork(t, store, local)
			requireLocalWork(t, store, shared)
			for _, gone := range []db.Issue{purged, accepted} {
				_, err = store.IssueByUID(ctx, gone.UID, db.IncludeDeletedYes)
				require.ErrorIs(t, err, db.ErrNotFound)
			}

			// Skipped work stays local. Held work still goes out once push is on.
			binding, err := store.EnableFederationPush(ctx, project.ID, 0)
			require.NoError(t, err)
			pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
			require.NoError(t, err)
			require.Equal(t, skipped, len(pending) == 0)
			require.Equal(t, !skipped, slices.ContainsFunc(pending, func(event db.Event) bool {
				return event.Type == "issue.created" && *event.IssueUID == local.UID
			}))
		})
	}
	t.Run("skipping one quarantine keeps only its listed events", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "skip-listed-only")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		earlier, earlierCreated, earlierComment := createLocalWork(t, store, project)
		later, laterCreated, laterComment := createLocalWork(t, store, project)
		q1, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush,
			FirstEventID: earlierCreated.ID, LastEventID: earlierComment.ID,
			EventUIDs: []string{earlierCreated.UID, earlierComment.UID}, Error: "refused", CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		q2, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
			ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush,
			FirstEventID: laterCreated.ID, LastEventID: laterComment.ID,
			EventUIDs: []string{laterCreated.UID, laterComment.UID}, Error: "refused", CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q2.ID, ProjectID: project.ID, Actor: "operator"})
		require.NoError(t, err)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.Zero(t, binding.PushCursorEventID)
		pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Equal(t, []string{earlierCreated.UID, earlierComment.UID}, []string{pending[0].UID, pending[1].UID})
		require.Len(t, pending, 2)

		// Retrying and accepting the earlier group then resetting must keep only the skipped later task.
		_, err = store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{ID: q1.ID, ProjectID: project.ID, Actor: "operator"})
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, project.ID, []string{earlierCreated.UID, earlierComment.UID}))
		binding, err = store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		requireLocalWork(t, store, later)
		_, err = store.IssueByUID(ctx, earlier.UID, db.IncludeDeletedYes)
		require.ErrorIs(t, err, db.ErrNotFound)
	})
	t.Run("a move cannot send a skipped comment", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"skipped-comment-a", "skipped-comment-b", "skipped-comment-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		issue := createHubIssue(t, store, projects[0])
		skipFederationPush(t, store, projects[0], createLocalComment(t, store, issue))
		moved := hubMoveIssue(t, store, issue, projects[0], projects[1])
		requireLocalWork(t, store, moved)
		for _, to := range []db.Project{projects[0], projects[2]} {
			requireRejoinMove(t, store, moved, projects[1], to, db.ErrFederatedMoveUnsharedHistory)
		}
	})
	t.Run("a move cannot send a kept dependent reply after a hub move", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"dependent-reply-a", "dependent-reply-b", "dependent-reply-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		taskA := createHubIssue(t, store, projects[0])
		taskB := createHubIssue(t, store, projects[0])
		unrelated := createHubIssue(t, store, projects[0])
		_, err := store.LeaveFederationReplica(ctx, projects[0].ID)
		require.NoError(t, err)
		commentA, commentAEvent, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: taskA.ID, Author: "old-actor", Body: "local note"})
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projects[0])
		kept, err := store.KeepFederationEventLocal(ctx, projects[0].ID, commentAEvent.ID)
		require.NoError(t, err)
		require.True(t, kept)
		_, replyEvent, err := store.CreateComment(ctx, db.CreateCommentParams{
			IssueID: taskB.ID, Author: "new-actor", Body: "local note",
			ReplyToUID: commentA.UID, ReplyKind: "reply",
		})
		require.NoError(t, err)
		kept, err = store.KeepFederationCommentDependentLocal(ctx, projects[0].ID, replyEvent.ID)
		require.NoError(t, err)
		require.True(t, kept)

		movedB := hubMoveIssue(t, store, taskB, projects[0], projects[1])
		movedUnrelated := hubMoveIssue(t, store, unrelated, projects[0], projects[1])
		requireLocalWork(t, store, movedB)
		for _, to := range []db.Project{projects[0], projects[2]} {
			requireRejoinMove(t, store, movedB, projects[1], to, db.ErrFederatedMoveUnsharedHistory)
		}
		requireRejoinMove(t, store, movedUnrelated, projects[1], projects[2], nil)
	})
	t.Run("purged task skipped history does not block unrelated moves", func(t *testing.T) {
		ctx := t.Context()
		projectA, err := store.CreateProject(ctx, "purged-skip-a")
		require.NoError(t, err)
		projectB, err := store.CreateProject(ctx, "purged-skip-b")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projectA, projectB)
		purged := createHubIssue(t, store, projectA)
		shared := createHubIssue(t, store, projectA)
		incoming := createHubIssue(t, store, projectB)
		commentEvent := createLocalComment(t, store, purged)
		_, labelEvent, err := store.AddLabelAndEvent(ctx, purged.ID, db.LabelEventParams{Label: "triage", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, projectA, commentEvent, labelEvent)
		binding, err := store.FederationBindingByProject(ctx, projectA.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projectA.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projectA, shared)
		_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
		require.ErrorIs(t, err, db.ErrNotFound)

		reloadedShared, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		requireRejoinMove(t, store, reloadedShared, projectA, projectB, nil)
		requireRejoinMove(t, store, incoming, projectB, projectA, nil)
	})
	t.Run("a move cannot send a skipped title before reset", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"skipped-title-a", "skipped-title-b", "skipped-title-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		shared := createHubIssue(t, store, projects[0])
		_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: shared.ID, Title: new("skipped rename"), Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, projects[0], *edit)

		moved := hubMoveIssue(t, store, shared, projects[0], projects[1])
		requireRejoinMove(t, store, moved, projects[1], projects[2], db.ErrFederatedMoveUnsharedHistory)

		// Once project B (the task's current project) resets and pulls the hub's
		// baseline, the skipped title edit is gone and moving from B to C succeeds.
		binding, err := store.FederationBindingByProject(ctx, projects[1].ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projects[1].ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projects[1], shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "shared", reloaded.Title)
		requireRejoinMove(t, store, reloaded, projects[1], projects[2], nil)
	})
	t.Run("removed skipped label does not come back after reset", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "skipped-label-toggle")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		shared := createHubIssue(t, store, project)
		_, added, err := store.AddLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "temp", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		removed, err := store.RemoveLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "temp", EventType: "issue.unlabeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, added, removed)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		labels, err := store.LabelsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Empty(t, labels)
	})
	t.Run("stale skipped link to purged task does not block moves after reset", func(t *testing.T) {
		ctx := t.Context()
		projectA, err := store.CreateProject(ctx, "stale-link-a")
		require.NoError(t, err)
		projectB, err := store.CreateProject(ctx, "stale-link-b")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projectA, projectB)
		purged := createHubIssue(t, store, projectA)
		shared := createHubIssue(t, store, projectA)
		incoming := createHubIssue(t, store, projectB)
		_, linkEvent, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: shared.ID, ToIssueID: purged.ID, Type: "blocks", Author: "new-actor",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: shared.ID,
			FromShortID: shared.ShortID, FromUID: shared.UID,
			ToShortID: purged.ShortID, ToUID: purged.UID, Actor: "new-actor",
		})
		require.NoError(t, err)
		skipFederationPush(t, store, projectA, linkEvent)
		binding, err := store.FederationBindingByProject(ctx, projectA.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projectA.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projectA, shared)
		_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
		require.ErrorIs(t, err, db.ErrNotFound)

		reloadedShared, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		requireRejoinMove(t, store, reloadedShared, projectA, projectB, nil)
		requireRejoinMove(t, store, incoming, projectB, projectA, nil)
	})
	t.Run("moving a skipped link peer is blocked", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"link-peer-a", "link-peer-b", "link-peer-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		taskA := createHubIssue(t, store, projects[0])
		taskB := createHubIssue(t, store, projects[1])
		_, linkEvent, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: taskA.ID, ToIssueID: taskB.ID, Type: "blocks", Author: "new-actor",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: taskA.ID,
			FromShortID: taskA.ShortID, FromUID: taskA.UID,
			ToShortID: taskB.ShortID, ToUID: taskB.UID, Actor: "new-actor",
		})
		require.NoError(t, err)
		skipFederationPush(t, store, projects[0], linkEvent)
		binding, err := store.FederationBindingByProject(ctx, projects[0].ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projects[0].ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projects[0], taskA)

		reloadedB, err := store.IssueByUID(ctx, taskB.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		requireRejoinMove(t, store, reloadedB, projects[1], projects[2], db.ErrFederatedMoveUnsharedHistory)
	})
	t.Run("removed skipped link does not come back after reset", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "skipped-link-toggle")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		first := createHubIssue(t, store, project)
		second := createHubIssue(t, store, project)
		// Add a related link that survives, plus a blocks link that is removed.
		_, relatedEvent, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: first.ID, ToIssueID: second.ID, Type: "related", Author: "new-actor",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: first.ID,
			FromShortID: first.ShortID, FromUID: first.UID,
			ToShortID: second.ShortID, ToUID: second.UID, Actor: "new-actor",
		})
		require.NoError(t, err)
		link, added, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: first.ID, ToIssueID: second.ID, Type: "blocks", Author: "new-actor",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: first.ID,
			FromShortID: first.ShortID, FromUID: first.UID,
			ToShortID: second.ShortID, ToUID: second.UID, Actor: "new-actor",
		})
		require.NoError(t, err)
		removed, err := store.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{
			EventType: "issue.unlinked", EventIssueID: first.ID,
			FromShortID: first.ShortID, FromUID: first.UID,
			ToShortID: second.ShortID, ToUID: second.UID, Actor: "new-actor",
		})
		require.NoError(t, err)
		skipFederationPush(t, store, project, relatedEvent, added, removed)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		// Restore both tasks so a retained blocks link would actually materialize.
		pullHubSnapshot(t, store, project, first, second)
		reloadedFirst, err := store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = store.IssueByUID(ctx, second.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		links, err := store.LinksByIssue(ctx, reloadedFirst.ID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		require.Equal(t, "related", links[0].Type)
	})
	t.Run("skipped label removed later and pushed stays removed after reset", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "skipped-label-pushed-remove")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		shared := createHubIssue(t, store, project)
		_, added, err := store.AddLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "ephemeral", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, added)
		removed, err := store.RemoveLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "ephemeral", EventType: "issue.unlabeled", Actor: "new-actor"})
		require.NoError(t, err)
		require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, removed.ID))
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		labels, err := store.LabelsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Empty(t, labels)
	})
	t.Run("skipped title behind pending work clears when destination resets", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"pending-title-a", "pending-title-b", "pending-title-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		shared := createHubIssue(t, store, projects[0])
		// Unrelated pending local task keeps project A's push cursor at 0.
		_, _, _ = createLocalWork(t, store, projects[0])
		_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: shared.ID, Title: new("skipped rename"), Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, projects[0], *edit)
		moved := hubMoveIssue(t, store, shared, projects[0], projects[1])
		requireRejoinMove(t, store, moved, projects[1], projects[2], db.ErrFederatedMoveUnsharedHistory)

		binding, err := store.FederationBindingByProject(ctx, projects[1].ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projects[1].ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projects[1], shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "shared", reloaded.Title)
		requireRejoinMove(t, store, reloaded, projects[1], projects[2], nil)
	})
	t.Run("skipped comment on previously moved task unblocks moves after reset", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"moved-comment-a", "moved-comment-b", "moved-comment-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		issue := createHubIssue(t, store, projects[0])
		moved := hubMoveIssue(t, store, issue, projects[0], projects[1])
		comment := createLocalComment(t, store, moved)
		skipFederationPush(t, store, projects[1], comment)
		requireRejoinMove(t, store, moved, projects[1], projects[2], db.ErrFederatedMoveUnsharedHistory)

		binding, err := store.FederationBindingByProject(ctx, projects[1].ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projects[1].ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projects[1], moved)
		reloaded, err := store.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := store.CommentsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Empty(t, comments)
		requireRejoinMove(t, store, reloaded, projects[1], projects[2], nil)
	})
	t.Run("read-only rejoin drops earlier skipped scalar edit on reset", func(t *testing.T) {
		ctx := t.Context()
		projectA, err := store.CreateProject(ctx, "rejoin-drops-skipped-a")
		require.NoError(t, err)
		projectB, err := store.CreateProject(ctx, "rejoin-drops-skipped-b")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projectA, projectB)
		shared := createHubIssue(t, store, projectA)
		// Leave an earlier unresolved creation so push_cursor stays 0 when leaving.
		_, _, _ = createLocalWork(t, store, projectA)
		_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: shared.ID, Title: new("skipped rename"), Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, projectA, *edit)

		_, err = store.LeaveFederationReplica(ctx, projectA.ID)
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: projectA.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 1, HubProjectUID: projectA.UID, Actor: "new-actor", Enabled: true, PushEnabled: false,
		})
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProject(ctx, projectA.ID, 1, 0))
		pullHubSnapshot(t, store, projectA, shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "shared", reloaded.Title)
		_, err = store.EnableFederationPush(ctx, projectA.ID, 0)
		require.NoError(t, err)
		requireRejoinMove(t, store, reloaded, projectA, projectB, nil)
	})
	t.Run("skipped creation with embedded link blocks moving peer across projects", func(t *testing.T) {
		ctx := t.Context()
		projects := make([]db.Project, 3)
		for i, name := range []string{"embedded-link-a", "embedded-link-b", "embedded-link-c"} {
			var err error
			projects[i], err = store.CreateProject(ctx, name)
			require.NoError(t, err)
		}
		bindRejoinSpokes(t, store, projects...)
		peer := createHubIssue(t, store, projects[1])
		localTask, created, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projects[0].ID, Title: "local with link", Author: "new-actor",
			Links: []db.InitialLink{{Type: "blocks", ToNumber: peer.ID, ExpectedProjectUID: projects[1].UID}},
		})
		require.NoError(t, err)
		skipFederationPush(t, store, projects[0], created)
		binding, err := store.FederationBindingByProject(ctx, projects[0].ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projects[0].ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, projects[0])
		_, err = store.IssueByUID(ctx, localTask.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		reloadedPeer, err := store.IssueByUID(ctx, peer.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		requireRejoinMove(t, store, reloadedPeer, projects[1], projects[2], db.ErrFederatedMoveUnsharedHistory)
	})
	t.Run("two consecutive resets keep surviving skipped work", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "consecutive-resets")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		shared := createHubIssue(t, store, project)
		comment := createLocalComment(t, store, shared)
		_, labelEv, err := store.AddLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "keep-across-two-resets", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, comment, labelEv)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		// First reset clears projection; second reset runs before the baseline arrives.
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 2, 1, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := store.CommentsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Equal(t, "local note", comments[0].Body)
		labels, err := store.LabelsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, labels, 1)
		require.Equal(t, "keep-across-two-resets", labels[0].Label)
	})
	t.Run("later edit to skipped creation stays local instead of re-quarantining", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "skipped-creation-dependent-edit")
		require.NoError(t, err)
		otherProject, err := store.CreateProject(ctx, "skipped-creation-dependent-edit-peer")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project, otherProject)
		unrelatedOut := createHubIssue(t, store, project)
		unrelatedIn := createHubIssue(t, store, otherProject)
		localTask, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "skipped local", Author: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, created)
		_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: localTask.ID, Title: new("renamed locally"), Actor: "new-actor"})
		require.NoError(t, err)
		kept, err := store.KeepFederationDependentLocal(ctx, project.ID, edit.ID)
		require.NoError(t, err)
		require.True(t, kept)
		// Editing a skipped local creation must not turn on project-wide rejoin move blocking.
		requireRejoinMove(t, store, localTask, project, otherProject, db.ErrFederatedMoveUnsharedHistory)
		requireRejoinMove(t, store, unrelatedOut, project, otherProject, nil)
		requireRejoinMove(t, store, unrelatedIn, otherProject, project, nil)
		maxLocal, err := store.MaxLocalOriginEventID(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, maxLocal))
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project)
		got, err := store.IssueByUID(ctx, localTask.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "renamed locally", got.Title)
	})
	t.Run("two consecutive resets keep surviving skipped work when a local-only task is present", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "consecutive-resets-with-local-task")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		shared := createHubIssue(t, store, project)
		localTask, created, localComment := createLocalWork(t, store, project)
		comment := createLocalComment(t, store, shared)
		_, labelEv, err := store.AddLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "keep-with-local-task", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, created, localComment, comment, labelEv)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		// First reset restores localTask immediately, leaving the projection non-empty
		// while shared has not been downloaded yet when the second reset runs.
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 2, 1, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, shared)
		requireLocalWork(t, store, localTask)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := store.CommentsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Equal(t, "local note", comments[0].Body)
		labels, err := store.LabelsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, labels, 1)
		require.Equal(t, "keep-with-local-task", labels[0].Label)
	})
	t.Run("second reset after partial baseline download keeps surviving skipped work", func(t *testing.T) {
		ctx := t.Context()
		project, err := store.CreateProject(ctx, "second-reset-partial-baseline")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, project)
		otherShared := createHubIssue(t, store, project)
		shared := createHubIssue(t, store, project)
		comment := createLocalComment(t, store, shared)
		_, labelEv, err := store.AddLabelAndEvent(ctx, shared.ID, db.LabelEventParams{Label: "keep-after-partial-page", EventType: "issue.labeled", Actor: "new-actor"})
		require.NoError(t, err)
		skipFederationPush(t, store, project, comment, labelEv)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		// First reset completes, then only page 1 (otherShared) arrives before a second purge resets again.
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 1, 0, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, otherShared)
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, project.ID, 2, 1, store.InstanceUID(), binding.PushCursorEventID))
		pullHubSnapshot(t, store, project, otherShared, shared)
		reloaded, err := store.IssueByUID(ctx, shared.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := store.CommentsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Equal(t, "local note", comments[0].Body)
		labels, err := store.LabelsByIssue(ctx, reloaded.ID)
		require.NoError(t, err)
		require.Len(t, labels, 1)
		require.Equal(t, "keep-after-partial-page", labels[0].Label)
	})
	t.Run("skipped edit does not block moving an unrelated task", func(t *testing.T) {
		ctx := t.Context()
		projectA, err := store.CreateProject(ctx, "unrelated-move-a")
		require.NoError(t, err)
		projectB, err := store.CreateProject(ctx, "unrelated-move-b")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projectA, projectB)
		affected := createHubIssue(t, store, projectA)
		unrelatedA := createHubIssue(t, store, projectA)
		unrelatedB := createHubIssue(t, store, projectB)
		comment := createLocalComment(t, store, affected)
		skipFederationPush(t, store, projectA, comment)
		requireRejoinMove(t, store, affected, projectA, projectB, db.ErrFederatedMoveUnsharedHistory)
		requireRejoinMove(t, store, unrelatedA, projectA, projectB, nil)
		requireRejoinMove(t, store, unrelatedB, projectB, projectA, nil)
	})
	t.Run("back-to-back cross-project resets keep skipped links", func(t *testing.T) {
		ctx := t.Context()
		projectA, err := store.CreateProject(ctx, "cross-reset-link-a")
		require.NoError(t, err)
		projectB, err := store.CreateProject(ctx, "cross-reset-link-b")
		require.NoError(t, err)
		bindRejoinSpokes(t, store, projectA, projectB)
		taskA1 := createHubIssue(t, store, projectA)
		taskA2 := createHubIssue(t, store, projectA)
		taskB := createHubIssue(t, store, projectB)
		_, linkedEv, err := store.CreateLinkAndEvent(ctx,
			db.CreateLinkParams{FromIssueID: taskA1.ID, ToIssueID: taskB.ID, Type: "blocks", Author: "new-actor"},
			db.LinkEventParams{EventType: "issue.linked", EventIssueID: taskA1.ID, FromShortID: taskA1.ShortID, FromUID: taskA1.UID, ToShortID: taskB.ShortID, ToUID: taskB.UID, Actor: "new-actor"})
		require.NoError(t, err)
		atomicRes, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
			IssueID:   taskA2.ID,
			Actor:     "new-actor",
			AddBlocks: []int64{taskB.ID},
		})
		require.NoError(t, err)
		require.Len(t, atomicRes.Events, 1)
		skipFederationPush(t, store, projectA, linkedEv, atomicRes.Events[0])
		bindingA, err := store.FederationBindingByProject(ctx, projectA.ID)
		require.NoError(t, err)
		bindingB, err := store.FederationBindingByProject(ctx, projectB.ID)
		require.NoError(t, err)
		// Project B resets first (clearing taskB and its links), then Project A resets
		// before Project B downloads its baseline.
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projectB.ID, 1, 0, store.InstanceUID(), bindingB.PushCursorEventID))
		require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, projectA.ID, 1, 0, store.InstanceUID(), bindingA.PushCursorEventID))
		pullHubSnapshot(t, store, projectB, taskB)
		pullHubSnapshot(t, store, projectA, taskA1, taskA2)
		reloadedA1, err := store.IssueByUID(ctx, taskA1.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		linksA1, err := store.LinksByIssue(ctx, reloadedA1.ID)
		require.NoError(t, err)
		require.Len(t, linksA1, 1)
		require.Equal(t, taskB.UID, linksA1[0].ToIssueUID)
		reloadedA2, err := store.IssueByUID(ctx, taskA2.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		linksA2, err := store.LinksByIssue(ctx, reloadedA2.ID)
		require.NoError(t, err)
		require.Len(t, linksA2, 1)
		require.Equal(t, taskB.UID, linksA2[0].ToIssueUID)
	})
	return nil
}

func hubMoveIssue(t *testing.T, store db.Storage, issue db.Issue, from, to db.Project) db.Issue {
	t.Helper()
	ctx := t.Context()
	origin, err := uid.New()
	require.NoError(t, err)
	document := string(dbtest.IssueDocument(t, issue.UID, jsontext.Value(`{"uid":"`+issue.UID+`","short_id":"`+issue.ShortID+`","title":"`+issue.Title+`"}`)))
	inserted, err := store.InsertRemoteEvent(ctx, to.ID, dbtest.NewRemoteEvent(t, to, &issue.UID, "issue.moved", "hub-actor", origin, time.Now().UnixMilli()+1, jsontext.Value(
		`{"issue_uid":"`+issue.UID+`","from_project_uid":"`+from.UID+`","to_project_uid":"`+to.UID+`","from_short_id":"`+issue.ShortID+`","to_short_id":"`+issue.ShortID+`","snapshot":`+document+`}`)))
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, store.MaterializeFederatedProject(ctx, to.ID))
	moved, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, to.ID, moved.ProjectID)
	return moved
}

func createLocalWork(t *testing.T, store db.Storage, project db.Project) (db.Issue, db.Event, db.Event) {
	t.Helper()
	issue, created, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "local task", Author: "new-actor"})
	require.NoError(t, err)
	return issue, created, createLocalComment(t, store, issue)
}

func createLocalComment(t *testing.T, store db.Storage, issue db.Issue) db.Event {
	t.Helper()
	_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "local note"})
	require.NoError(t, err)
	return event
}

func skipFederationPush(t *testing.T, store db.Storage, project db.Project, events ...db.Event) {
	t.Helper()
	require.NotEmpty(t, events)
	uids := make([]string, len(events))
	firstID, lastID := events[0].ID, events[0].ID
	for i, event := range events {
		uids[i] = event.UID
		firstID = min(firstID, event.ID)
		lastID = max(lastID, event.ID)
	}
	quarantine, err := store.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{
		ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: firstID,
		LastEventID: lastID, EventUIDs: uids, Error: "references unknown issue", CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = store.SkipFederationQuarantine(t.Context(), db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: project.ID, Actor: "operator"})
	require.NoError(t, err)
}

// requireLocalWork checks that the task still has its title and local comment.
func requireLocalWork(t *testing.T, store db.Storage, want db.Issue) {
	t.Helper()
	got, err := store.IssueByUID(t.Context(), want.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, want.ProjectID, got.ProjectID)
	require.Equal(t, want.Title, got.Title)
	comments, err := store.CommentsByIssue(t.Context(), got.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "local note", comments[0].Body)
}

// pullHubSnapshot applies the baseline page a spoke pulls right after a reset.
// It is older than the local edits, so any edit the reset kept would win.
func pullHubSnapshot(t *testing.T, store db.Storage, project db.Project, issues ...db.Issue) {
	t.Helper()
	origin, err := uid.New()
	require.NoError(t, err)
	page := make([]db.RemoteEvent, 0, 1+len(issues))
	page = append(page, dbtest.NewRemoteEvent(t, project, nil, "project.federation_enabled", "hub-actor", origin, 400, jsontext.Value(`{"project_uid":"`+project.UID+`","project_name":"`+project.Name+`","metadata":{}}`)))
	uids := []string{page[0].EventUID}
	for i, issue := range issues {
		uidCopy := issue.UID
		ev := dbtest.NewRemoteEvent(t, project, &uidCopy, "issue.snapshot", "hub-actor", origin, int64(401+i), dbtest.IssueDocument(t, issue.UID, jsontext.Value(`{"uid":"`+issue.UID+`","title":"shared","author":"hub-actor","status":"open","metadata":{}}`)))
		page = append(page, ev)
		uids = append(uids, ev.EventUID)
	}
	inserted, err := store.InsertRemoteEvents(t.Context(), project.ID, page)
	require.NoError(t, err)
	for _, ok := range inserted {
		require.True(t, ok)
	}
	require.NoError(t, db.MaterializeFederatedEvents(t.Context(), store, project.ID, uids))
}
