package relaytest

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// RunRelayPushHoldsStorage exercises the shared storage contracts for per-task
// relay push holds, follow-up absorption, close/reopen span detection, and
// group deferral across SQLite and PostgreSQL.
func RunRelayPushHoldsStorage(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "relay-push-holds-storage")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     project.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub.example",
		HubProjectID:  42,
		HubProjectUID: project.UID,
		Actor:         "member",
		Enabled:       true,
		PushEnabled:   true,
	})
	require.NoError(t, err)

	rootUID := "00000000000000000000000002"
	rootPub, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID:   project.UID,
		AuthorityUID: rootUID,
		KeyID:        db.RootPublicKeyID(rootPub),
		PublicKey:    rootPub,
	}))

	bindingUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion:     db.RelayProtocolVersion,
		BindingUID:          bindingUID,
		UpstreamInstanceUID: rootUID,
		AuthorityUID:        rootUID,
		HubPath:             []string{rootUID, store.InstanceUID()},
		LocalActor:          "member",
		ResetEpoch:          1,
	})
	require.NoError(t, err)

	// No holds initially, no sendable events yet.
	holds, err := store.ActiveRelayPushHolds(ctx, bindingUID)
	require.NoError(t, err)
	require.Empty(t, holds)
	sendable, err := store.HasSendableRelayOutboxEvents(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.False(t, sendable)

	// Create two independent tasks, plus a close/reopen span on the healthy one.
	badIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Refused task",
		Author:    "member",
	})
	require.NoError(t, err)
	healthyIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "Healthy task",
		Author:    "member",
	})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, healthyIssue.ID, "done", "member", "done", nil)
	require.NoError(t, err)
	_, _, _, err = store.ReopenIssue(ctx, healthyIssue.ID, "member")
	require.NoError(t, err)

	initial, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, initial, 4)

	// ReopenedRelayIssuesAfter spots the reopen sitting past the close sequence.
	closedSeq := initial[2].Sequence
	reopenedSeq := initial[3].Sequence
	span, err := store.ReopenedRelayIssuesAfter(ctx, bindingUID, 1, closedSeq, []string{healthyIssue.UID})
	require.NoError(t, err)
	require.Equal(t, reopenedSeq, span.LastSequence)
	require.Equal(t, 1, span.ExtraCount)
	require.Contains(t, span.IssueUIDs, healthyIssue.UID)

	noSpan, err := store.ReopenedRelayIssuesAfter(ctx, bindingUID, 1, reopenedSeq, []string{healthyIssue.UID})
	require.NoError(t, err)
	require.Zero(t, noSpan.LastSequence)
	require.Zero(t, noSpan.ExtraCount)

	// DeferRelayOutboxGroup moves badIssue behind healthyIssue's events.
	deferred, err := store.DeferRelayOutboxGroup(ctx, bindingUID, 1, []string{badIssue.UID})
	require.NoError(t, err)
	require.Equal(t, 1, deferred)
	reordered, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, reordered, 4)
	require.Equal(t, initial[0].SourceUID, reordered[3].SourceUID,
		"deferred group must move to the back of the outbox")

	// HoldRelayPushQuarantine moves badIssue into an active hold while leaving
	// healthyIssue sendable.
	quarantine, hold, err := store.HoldRelayPushQuarantine(ctx, db.HoldRelayPushQuarantineParams{
		ProjectID:    project.ID,
		BindingUID:   bindingUID,
		ResetEpoch:   1,
		SeedSubjects: []string{badIssue.UID},
		Error:        "hub refused task",
		Now:          time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.Positive(t, quarantine.ID)
	require.Equal(t, quarantine.ID, hold.QuarantineID)
	require.Contains(t, hold.Subjects, badIssue.UID)
	require.Len(t, hold.Envelopes, 1)

	holds, err = store.ActiveRelayPushHolds(ctx, bindingUID)
	require.NoError(t, err)
	require.Len(t, holds, 1)
	require.Equal(t, hold.QuarantineID, holds[0].QuarantineID)

	sendable, err = store.HasSendableRelayOutboxEvents(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.True(t, sendable)

	// Follow-up local edit on the held task is absorbed into its active hold.
	updatedTitle := "Refused task follow-up"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{
		IssueID: badIssue.ID,
		Title:   &updatedTitle,
		Actor:   "member",
	})
	require.NoError(t, err)

	absorbed, err := store.AbsorbHeldRelayOutboxEvents(ctx, project.ID, bindingUID, 1)
	require.NoError(t, err)
	require.Equal(t, 1, absorbed)

	holds, err = store.ActiveRelayPushHolds(ctx, bindingUID)
	require.NoError(t, err)
	require.Len(t, holds, 1)
	require.Len(t, holds[0].Envelopes, 2, "follow-up edit must be absorbed into the active hold")

	// Skipping active holds lets healthyIssue finish and leaves nothing sendable.
	skipCtx := db.WithRelaySkipActiveHolds(ctx)
	healthyBatch, err := store.PendingRelayDeliveries(skipCtx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, healthyBatch, 3)
	lastHealthy := healthyBatch[len(healthyBatch)-1]
	require.NoError(t, store.AckRelayDeliveries(ctx, bindingUID, 1, db.RelayStreamEvent, lastHealthy.Sequence, lastHealthy.Digest))

	sendable, err = store.HasSendableRelayOutboxEvents(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.False(t, sendable, "only held envelopes remain after healthy events are acknowledged")

	// Retrying the quarantine clears the hold and re-queues both held envelopes.
	_, err = store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
		ID:        quarantine.ID,
		ProjectID: project.ID,
		Actor:     "member",
		Reason:    "retry after hub fix",
		Now:       time.Date(2026, 5, 1, 0, 1, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	holds, err = store.ActiveRelayPushHolds(ctx, bindingUID)
	require.NoError(t, err)
	require.Empty(t, holds)
	sendable, err = store.HasSendableRelayOutboxEvents(ctx, bindingUID, 1)
	require.NoError(t, err)
	require.True(t, sendable)
	requeued, err := store.PendingRelayDeliveries(ctx, bindingUID, db.RelayStreamEvent, 10)
	require.NoError(t, err)
	require.Len(t, requeued, 2)
}
