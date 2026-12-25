package dbtest

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

func checkCloseVerificationFence(t *testing.T, store db.Storage) error {
	ctx := t.Context()

	source, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	dest, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "unrelated-project")
	require.NoError(t, err)

	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Target issue requiring verification",
		Author:    "alice",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: target.ID,
		Actor:   "alice",
		Patch:   map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
	})
	require.NoError(t, err)

	claim, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: target.ID,
		Author:  "alice",
		Body:    "Initial claim awaiting independent confirmation.",
	})
	require.NoError(t, err)

	// verify.required=true rejects done closes without confirmed evidence even without a fence.
	_, _, _, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:  target.ID,
		Reason:   "done",
		Actor:    "alice",
		Message:  "Attempted commit-only close without confirmed claim evidence.",
		Evidence: []db.Evidence{{Type: "commit", SHA: "abcdef1"}},
	})
	require.ErrorIs(t, err, db.ErrConfirmationRequired)

	confirmEvidence := []db.Evidence{{Type: "confirmed", Comment: claim.UID}}
	assertStale := func(fence int64) {
		t.Helper()
		f := fence
		_, events, changed, closeErr := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
			IssueID:                  target.ID,
			Reason:                   "done",
			Actor:                    "alice",
			Message:                  "Attempting close after concurrent confirmation invalidation.",
			Evidence:                 confirmEvidence,
			VerificationFenceEventID: &f,
		})
		require.ErrorIs(t, closeErr, db.ErrVerificationStale)
		require.False(t, changed)
		require.Empty(t, events)
		stillOpen, lookupErr := store.IssueByID(ctx, target.ID)
		require.NoError(t, lookupErr)
		require.Equal(t, "open", stillOpen.Status)
	}

	// 1. Concurrent soft-delete of an issue in the same project holding the confirmation.
	softDeleted, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Confirming issue to soft-delete",
		Author:    "bob",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    softDeleted.ID,
		Author:     "bob",
		Body:       "Independently confirmed the claim.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	fence, err := db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, softDeleted.ID, "bob", "withdrawn")
	require.NoError(t, err)
	assertStale(fence)

	// 2. Concurrent soft-delete + purge of a confirming issue removes its events;
	// purge_log still trips the fence.
	purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Confirming issue to purge",
		Author:    "bob",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    purged.ID,
		Author:     "bob",
		Body:       "Independently confirmed before purge.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, purged.ID, "bob", "cleanup")
	require.NoError(t, err)
	reason := "cleanup"
	_, err = store.PurgeIssue(ctx, purged.ID, "bob", &reason)
	require.NoError(t, err)
	assertStale(fence)

	// 3. Concurrent move of the confirming issue out of the project (event lives on dest).
	movedOut, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Confirming issue to move out",
		Author:    "bob",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    movedOut.ID,
		Author:     "bob",
		Body:       "Independently confirmed before moving out.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	movedOut, err = store.IssueByID(ctx, movedOut.ID)
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       movedOut.ID,
		FromProjectID: source.ID,
		ToProjectID:   dest.ID,
		IfMatchRev:    movedOut.Revision,
		Single:        true,
		Actor:         "bob",
	})
	require.NoError(t, err)
	assertStale(fence)

	// 3b. Concurrent move out + soft-delete + purge in dest removes the issue.moved
	// event and writes purge_log under dest; the propagated project stream reset on
	// source must still trip the fence.
	movedPurged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Confirming issue to move, soft-delete, and purge",
		Author:    "bob",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    movedPurged.ID,
		Author:     "bob",
		Body:       "Independently confirmed before move and purge.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	movedPurged, err = store.IssueByID(ctx, movedPurged.ID)
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       movedPurged.ID,
		FromProjectID: source.ID,
		ToProjectID:   dest.ID,
		IfMatchRev:    movedPurged.Revision,
		Single:        true,
		Actor:         "bob",
	})
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, movedPurged.ID, "bob", "cleanup")
	require.NoError(t, err)
	movePurgeReason := "cleanup"
	_, err = store.PurgeIssue(ctx, movedPurged.ID, "bob", &movePurgeReason)
	require.NoError(t, err)
	assertStale(fence)

	// 4. Concurrent author rewrite in the project can turn an independent confirmation into self-confirmation.
	rewritten, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Confirming issue for author rewrite",
		Author:    "carol",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    rewritten.ID,
		Author:     "carol",
		Body:       "Independently confirmed before author rewrite.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, err = store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
		ProjectID: source.ID,
		Actor:     "operator",
		From:      "carol",
		To:        "alice",
	})
	require.NoError(t, err)
	assertStale(fence)

	// 4b. Concurrent parent link change in the project (e.g. reparenting an
	// objecting issue under a scoped root) can expand a scoped token's visible
	// comment graph without giving target open children.
	scopeRoot, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Scoped root issue",
		Author:    "alice",
	})
	require.NoError(t, err)
	reparented, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Objecting issue reparented under scope root",
		Author:    "frank",
	})
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: reparented.ID,
		ToIssueID:   scopeRoot.ID,
		Type:        "parent",
		Author:      "frank",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: reparented.ID,
		FromShortID:  reparented.ShortID,
		FromUID:      reparented.UID,
		ToShortID:    scopeRoot.ShortID,
		ToUID:        scopeRoot.UID,
		Actor:        "frank",
	})
	require.NoError(t, err)
	assertStale(fence)

	// 5. Earlier completed purges (including a moved-then-purged issue's propagated
	// stream reset with no subsequent events) and non-invalidating concurrent
	// activity preserve a valid confirmation.
	earlierMovedPurged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Unrelated issue moved and purged before verification baseline",
		Author:    "dave",
	})
	require.NoError(t, err)
	validConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "Valid independent confirmation issue",
		Author:    "dave",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    validConfirm.ID,
		Author:     "dave",
		Body:       "Independently confirmed and untouched.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	unrelated, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: other.ID,
		Title:     "Unrelated project issue",
		Author:    "erin",
	})
	require.NoError(t, err)
	earlierMovedPurged, err = store.IssueByID(ctx, earlierMovedPurged.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       earlierMovedPurged.ID,
		FromProjectID: source.ID,
		ToProjectID:   dest.ID,
		IfMatchRev:    earlierMovedPurged.Revision,
		Single:        true,
		Actor:         "dave",
	})
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, earlierMovedPurged.ID, "dave", "obsolete")
	require.NoError(t, err)
	earlierReason := "obsolete"
	_, err = store.PurgeIssue(ctx, earlierMovedPurged.ID, "dave", &earlierReason)
	require.NoError(t, err)
	rawMaxID, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, source.ID)
	require.NoError(t, err)
	require.Greater(t, fence, rawMaxID)
	_, err = store.AddLabel(ctx, validConfirm.ID, "reviewed", "dave")
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       unrelated.ID,
		FromProjectID: other.ID,
		ToProjectID:   dest.ID,
		IfMatchRev:    unrelated.Revision,
		Single:        true,
		Actor:         "erin",
	})
	require.NoError(t, err)
	_, err = store.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
		ProjectID: dest.ID,
		Actor:     "operator",
		From:      "erin",
		To:        "frank",
	})
	require.NoError(t, err)

	closed, events, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:                  target.ID,
		Reason:                   "done",
		Actor:                    "alice",
		Message:                  "Closed after valid independent confirmation survived unrelated mutations.",
		Evidence:                 confirmEvidence,
		VerificationFenceEventID: &fence,
	})
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, events)
	require.Equal(t, "closed", closed.Status)

	// 6. A federated issue.created event carrying an embedded refute reply
	// materializes that reply without emitting issue.commented and must trip
	// the verification fence on both backends.
	fedProject, err := store.CreateProject(ctx, "federated-spoke")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, fedProject.ID, "alice")
	require.NoError(t, err)
	fedTarget, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: fedProject.ID,
		Title:     "Federated target issue",
		Author:    "alice",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: fedTarget.ID,
		Actor:   "alice",
		Patch:   map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
	})
	require.NoError(t, err)
	fedClaim, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: fedTarget.ID,
		Author:  "alice",
		Body:    "Federated claim awaiting confirmation.",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    fedTarget.ID,
		Author:     "bob",
		Body:       "Independently confirmed federated claim.",
		ReplyToUID: fedClaim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	fedFence, err := db.CloseVerificationFence(ctx, store, fedProject.ID)
	require.NoError(t, err)

	remoteIssueUID, err := uid.New()
	require.NoError(t, err)
	remoteCommentUID, err := uid.New()
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	embeddedPayload := fmt.Sprintf(
		`{"uid":%q,"title":"Remote issue with embedded refutation","author":"carol","status":"open","metadata":{},"comments":[{"comment_uid":%q,"author":"carol","body":"Refutes the claim via federated issue.created payload.","reply_to_uid":%q,"reply_kind":"refute","created_at":"2026-05-23T12:00:00Z"}]}`,
		remoteIssueUID, remoteCommentUID, fedClaim.UID,
	)
	remoteCreated := NewRemoteEvent(t, fedProject, &remoteIssueUID, "issue.created", "carol", origin, time.Now().Add(time.Hour).UnixMilli(), IssueDocument(t, remoteIssueUID, jsontext.Value(embeddedPayload)))
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        fedProject.ID,
		SpokeInstanceUID: origin,
		BoundActor:       "carol",
		EventFeatures:    feddb.SupportedEventFeatures,
		Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: remoteCreated}},
	})
	require.NoError(t, err)

	_, events, changed, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:                  fedTarget.ID,
		Reason:                   "done",
		Actor:                    "alice",
		Message:                  "Attempting close after federated issue.created embedded refutation.",
		Evidence:                 []db.Evidence{{Type: "confirmed", Comment: fedClaim.UID}},
		VerificationFenceEventID: &fedFence,
	})
	require.ErrorIs(t, err, db.ErrVerificationStale)
	require.False(t, changed)
	require.Empty(t, events)
	stillOpenFed, err := store.IssueByID(ctx, fedTarget.ID)
	require.NoError(t, err)
	require.Equal(t, "open", stillOpenFed.Status)

	// 7. A delayed federated issue.comment_edited stored in a moved issue's former
	// project updates the current issue in its destination and advances
	// attribution_ui_reset via RecordFederationCurrentProjectResets; closure in
	// the destination must return ErrVerificationStale.
	fedDest, err := store.CreateProject(ctx, "federated-dest")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, fedDest.ID, "alice")
	require.NoError(t, err)
	movedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: fedProject.ID,
		Title:     "Federated issue moved before delayed claim edit",
		Author:    "alice",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: movedIssue.ID,
		Actor:   "alice",
		Patch:   map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
	})
	require.NoError(t, err)
	movedClaim, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: movedIssue.ID,
		Author:  "alice",
		Body:    "Original claim before move and delayed edit.",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    movedIssue.ID,
		Author:     "bob",
		Body:       "Independently confirmed claim before move.",
		ReplyToUID: movedClaim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	movedIssue, err = store.IssueByID(ctx, movedIssue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       movedIssue.ID,
		FromProjectID: fedProject.ID,
		ToProjectID:   fedDest.ID,
		IfMatchRev:    movedIssue.Revision,
		Single:        true,
		Actor:         "alice",
	})
	require.NoError(t, err)

	destFence, err := db.CloseVerificationFence(ctx, store, fedDest.ID)
	require.NoError(t, err)

	editOrigin, err := uid.New()
	require.NoError(t, err)
	editPayload := fmt.Sprintf(
		`{"comment_uid":%q,"body":"Edited claim via delayed former-project event.","edited_at":"2026-05-23T12:05:00.000Z"}`,
		movedClaim.UID,
	)
	delayedEdit := NewRemoteEvent(
		t, fedProject, &movedIssue.UID, "issue.comment_edited", "alice", editOrigin,
		time.Now().Add(2*time.Hour).UnixMilli(), jsontext.Value(editPayload),
	)
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        fedProject.ID,
		SpokeInstanceUID: editOrigin,
		BoundActor:       "alice",
		EventFeatures:    feddb.SupportedEventFeatures,
		Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: delayedEdit}},
	})
	require.NoError(t, err)

	_, events, changed, err = store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:                  movedIssue.ID,
		Reason:                   "done",
		Actor:                    "alice",
		Message:                  "Attempting close after delayed former-project claim edit.",
		Evidence:                 []db.Evidence{{Type: "confirmed", Comment: movedClaim.UID}},
		VerificationFenceEventID: &destFence,
	})
	require.ErrorIs(t, err, db.ErrVerificationStale)
	require.False(t, changed)
	require.Empty(t, events)
	stillOpenMoved, err := store.IssueByID(ctx, movedIssue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", stillOpenMoved.Status)
	return nil
}
