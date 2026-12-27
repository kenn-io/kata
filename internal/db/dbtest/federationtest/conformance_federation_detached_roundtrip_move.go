package federationtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkFederationDetachedRoundTripMove verifies that local snapshot-less
// issue.moved events authored while detached are never treated as pending
// federated push events, never block push cursor folding or resets, and are
// excluded from relay outbox seeding, while federated snapshot-bearing moves
// and ordinary edits remain pending as expected.
func checkFederationDetachedRoundTripMove(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	shared, err := store.CreateProject(ctx, "detached-roundtrip-shared")
	require.NoError(t, err)
	localOnly, err := store.CreateProject(ctx, "detached-roundtrip-local")
	require.NoError(t, err)
	peer, err := store.CreateProject(ctx, "detached-roundtrip-peer")
	require.NoError(t, err)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     shared.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  1,
		HubProjectUID: shared.UID,
		Actor:         "worker",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)
	hubTask := createHubIssue(t, store, shared)

	// Disconnect, move hubTask out to localOnly and back to shared.
	_, err = store.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)
	movedOut, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       hubTask.ID,
		FromProjectID: shared.ID,
		ToProjectID:   localOnly.ID,
		IfMatchRev:    hubTask.Revision,
		Actor:         "worker",
	})
	require.NoError(t, err)
	movedBack, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       movedOut.Issue.ID,
		FromProjectID: localOnly.ID,
		ToProjectID:   shared.ID,
		IfMatchRev:    movedOut.Issue.Revision,
		Actor:         "worker",
	})
	require.NoError(t, err)

	// Rejoin with no edits after the local move: nothing should be pending.
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     shared.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  1,
		HubProjectUID: shared.UID,
		Actor:         "worker",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)

	pending, err := store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
	require.NoError(t, err)
	require.Empty(t, pending, "snapshot-less local move must not be queued for push")

	count, _, err := store.PendingFederationPushStats(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID)
	require.NoError(t, err)
	require.Zero(t, count, "snapshot-less local move must not be counted as pending")

	// A local move must not block disabling push when settled.
	disabled, err := store.DisableFederationPushWhenSettled(ctx, shared.ID, store.InstanceUID())
	require.NoError(t, err)
	require.False(t, disabled.PushEnabled)
	binding, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:         shared.ID,
		Role:              db.FederationRoleSpoke,
		HubURL:            "https://hub.example",
		HubProjectID:      1,
		HubProjectUID:     shared.UID,
		PushCursorEventID: binding.PushCursorEventID,
		Actor:             "worker",
		Enabled:           true,
		PushEnabled:       true,
	})
	require.NoError(t, err)

	// An edit after the local move IS pending, and acknowledging it folds the
	// push cursor past the skipped local move.
	_, editEvent, _, err := store.EditIssue(ctx, db.EditIssueParams{
		IssueID: movedBack.Issue.ID,
		Title:   new("edited after round trip"),
		Actor:   "worker",
	})
	require.NoError(t, err)

	pending, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, editEvent.UID, pending[0].UID)

	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, shared.ID, []string{editEvent.UID}))
	binding, err = store.FederationBindingByProject(ctx, shared.ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, binding.PushCursorEventID, editEvent.ID)

	// A federated (snapshot-bearing) move between two joined spokes MUST still
	// appear in PendingFederationPushEvents.
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     peer.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  2,
		HubProjectUID: peer.UID,
		Actor:         "worker",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)
	peerIssue := createHubIssue(t, store, peer)
	fedMove, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       peerIssue.ID,
		FromProjectID: peer.ID,
		ToProjectID:   shared.ID,
		IfMatchRev:    peerIssue.Revision,
		Actor:         "worker",
	})
	require.NoError(t, err)
	pending, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, fedMove.Event.UID, pending[0].UID)

	// After acknowledging the federated move, a second detached round-trip with
	// a standalone comment must not block ResetFederatedProjectIfNoPendingPush,
	// must clear the stale move-out record, and must preserve the standalone
	// comment in its original project stream without queueing it for push.
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, shared.ID, fedMove.Event.ID))
	_, err = store.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)
	current, err := store.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	movedOut2, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       current.ID,
		FromProjectID: shared.ID,
		ToProjectID:   localOnly.ID,
		IfMatchRev:    current.Revision,
		Actor:         "worker",
	})
	require.NoError(t, err)
	_, standaloneComment, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: movedOut2.Issue.ID,
		Body:    "standalone comment preserved across reset",
		Author:  "worker",
	})
	require.NoError(t, err)
	current, err = store.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       current.ID,
		FromProjectID: localOnly.ID,
		ToProjectID:   shared.ID,
		IfMatchRev:    current.Revision,
		Actor:         "worker",
	})
	require.NoError(t, err)
	binding, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     shared.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  1,
		HubProjectUID: shared.UID,
		Actor:         "worker",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProjectIfNoPendingPush(ctx, shared.ID, 10, 9, store.InstanceUID(), binding.PushCursorEventID))

	retained, err := store.EventsByUIDs(ctx, localOnly.ID, []string{standaloneComment.UID})
	require.NoError(t, err, "standalone comment must remain in localOnly after reset")
	require.Len(t, retained, 1)
	require.Equal(t, standaloneComment.ContentHash, retained[0].ContentHash)
	_, err = store.EventsByUIDs(ctx, localOnly.ID, []string{movedOut2.Event.UID})
	require.ErrorIs(t, err, db.ErrNotFound, "stale move-out event must be cleared by reset")
	pending, err = store.PendingFederationPushEvents(ctx, shared.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
	require.NoError(t, err)
	require.Empty(t, pending, "standalone comment must not be queued for push from shared")

	return nil
}
