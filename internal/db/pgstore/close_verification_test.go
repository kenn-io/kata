package pgstore

import (
	"context"
	"encoding/json/jsontext"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCloseVerification_PostgresConcurrentInvalidationAfterFirstRead(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Target issue closed concurrently with refutation",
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
		Body:    "Initial claim awaiting independent verification.",
	})
	require.NoError(t, err)
	confirming, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Confirming issue receiving refutation after close transaction first read",
		Author:    "bob",
	})
	require.NoError(t, err)
	confirmComment, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    confirming.ID,
		Author:     "bob",
		Body:       "Independently verified the claim before concurrent invalidation.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)

	fence, err := db.CloseVerificationFence(ctx, store, project.ID)
	require.NoError(t, err)

	// Commit a supersede reply invalidating the confirmation on confirming after
	// CloseIssueGuarded's first read (lockedIssueTx) has already established its
	// SERIALIZABLE snapshot. Because the reply targets confirmComment on
	// confirming (not target), it locks only confirming FOR UPDATE and projects
	// FOR SHARE and commits immediately while closeIssueWithEvents holds target
	// FOR UPDATE and projects FOR SHARE.
	var injected atomic.Bool
	store.closeAfterLockStage = func(stageCtx context.Context) error {
		if !injected.CompareAndSwap(false, true) {
			return nil
		}
		_, _, commentErr := store.CreateComment(stageCtx, db.CreateCommentParams{
			IssueID:    confirming.ID,
			Author:     "bob",
			Body:       "Superseding my earlier confirmation after discovering a regression.",
			ReplyToUID: confirmComment.UID,
			ReplyKind:  "supersede",
		})
		return commentErr
	}
	t.Cleanup(func() { store.closeAfterLockStage = nil })

	_, events, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:                  target.ID,
		Reason:                   "done",
		Actor:                    "alice",
		Message:                  "Attempting close while refutation commits after first read.",
		Evidence:                 []db.Evidence{{Type: "confirmed", Comment: claim.UID}},
		VerificationFenceEventID: &fence,
	})
	require.ErrorIs(t, err, db.ErrVerificationStale)
	require.False(t, changed)
	require.Empty(t, events)
	require.True(t, injected.Load())

	stillOpen, err := store.IssueByID(ctx, target.ID)
	require.NoError(t, err)
	require.Equal(t, "open", stillOpen.Status)

	// A non-invalidating concurrent mutation after first read still allows closure
	// once a valid independent confirmation is present.
	validConfirm, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Valid independent confirming issue",
		Author:    "carol",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID:    validConfirm.ID,
		Author:     "carol",
		Body:       "Independently verified the claim and remains valid.",
		ReplyToUID: claim.UID,
		ReplyKind:  "confirm",
	})
	require.NoError(t, err)
	fence, err = db.CloseVerificationFence(ctx, store, project.ID)
	require.NoError(t, err)

	var labelInjected atomic.Bool
	store.closeAfterLockStage = func(stageCtx context.Context) error {
		if !labelInjected.CompareAndSwap(false, true) {
			return nil
		}
		_, labelErr := store.AddLabel(stageCtx, validConfirm.ID, "reviewed", "carol")
		return labelErr
	}

	closed, events, changed, err := store.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID:                  target.ID,
		Reason:                   "done",
		Actor:                    "alice",
		Message:                  "Closed after valid confirmation survived concurrent label write.",
		Evidence:                 []db.Evidence{{Type: "confirmed", Comment: claim.UID}},
		VerificationFenceEventID: &fence,
	})
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, events)
	require.True(t, labelInjected.Load())
	require.Equal(t, "closed", closed.Status)
}
