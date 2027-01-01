package relaytest

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// RunFederationClaimCleanupUpdatesSnapshot checks when claim cleanup advances the UI snapshot cursor.
func RunFederationClaimCleanupUpdatesSnapshot(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "claim-cleanup")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Pending", Author: "member"})
	require.NoError(t, err)
	pending, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: issue.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "member", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	ui := store.(db.UIStore)
	before, err := ui.UIEventCursor(ctx)
	require.NoError(t, err)
	require.NoError(t, store.RejectPendingClaim(ctx, pending.RequestUID, "denied", time.Now().UTC()))
	applyCtx, capture := db.WithFederationMoveResetCapture(ctx)
	require.NoError(t, store.MaterializeFederatedProject(applyCtx, project.ID))
	_, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	after, err := ui.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Greater(t, after, before)
	require.Len(t, capture.Resets, 1)
	require.Equal(t, project.ID, capture.Resets[0].ProjectID)
	require.Equal(t, after, capture.Resets[0].EventID)

	retained, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "With history", Author: "member"})
	require.NoError(t, err)
	request, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: retained.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "member", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, store.RejectPendingClaim(ctx, request.RequestUID, "denied", time.Now().UTC()))
	before, err = ui.UIEventCursor(ctx)
	require.NoError(t, err)
	applyCtx, capture = db.WithFederationMoveResetCapture(ctx)
	require.NoError(t, store.MaterializeFederatedProject(applyCtx, project.ID))
	_, err = store.IssueByUID(ctx, retained.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	after, err = ui.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Empty(t, capture.Resets)

	otherProject, err := store.CreateProject(ctx, "other-claim")
	require.NoError(t, err)
	shared, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: otherProject.ID, Title: "Shared", Author: "member"})
	require.NoError(t, err)
	params := db.PendingClaimParams{
		ProjectID: otherProject.ID, IssueRef: shared.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "member", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	}
	first, err := store.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	params.Principal.Holder = "other"
	_, err = store.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: otherProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: otherProject.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, otherProject.ID, 1, 0))
	require.NoError(t, store.RejectPendingClaim(ctx, first.RequestUID, "denied", time.Now().UTC()))
	before, err = ui.UIEventCursor(ctx)
	require.NoError(t, err)
	applyCtx, capture = db.WithFederationMoveResetCapture(ctx)
	require.NoError(t, store.MaterializeFederatedProject(applyCtx, otherProject.ID))
	_, err = store.IssueByUID(ctx, shared.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	after, err = ui.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Empty(t, capture.Resets)
}

// RunFederationResetIgnoresRejectedPendingClaims verifies terminal claim
// requests no longer block lifecycle cleanup after they stop awaiting a hub.
func RunFederationResetIgnoresRejectedPendingClaims(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "terminal-claim-project")
	require.NoError(t, err)
	issue, issueEvent, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Retried request", Author: "member",
	})
	require.NoError(t, err)
	pending, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: issue.UID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(), Holder: "bound-actor", ClientKind: "cli",
		},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, store.RejectPendingClaim(ctx, pending.RequestUID, "lease denied by hub", time.Now().UTC()))
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		PushCursorEventID: issueEvent.ID, Actor: "bound-actor", Enabled: true,
	})
	require.NoError(t, err)
	const rootUID = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion,
		BindingUID:      "00000000000000000000000005", UpstreamInstanceUID: rootUID,
		AuthorityUID: rootUID, HubPath: []string{rootUID, store.InstanceUID()},
		LocalActor: "bound-actor", ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
	count, err := store.CountPendingClaims(ctx, project.ID)
	require.NoError(t, err)
	require.Zero(t, count, "rejected rows are no longer pending claim work")

	lifecycle, ok := store.(interface {
		ValidateRelayLifecycle(context.Context, int64) error
		FenceRelayDisconnect(context.Context, int64) error
	})
	require.True(t, ok, "native relay lifecycle guards are required")
	require.NoError(t, lifecycle.ValidateRelayLifecycle(ctx, project.ID),
		"a rejected claim must not block federation archive/reset cleanup")
	require.NoError(t, lifecycle.FenceRelayDisconnect(ctx, project.ID),
		"a rejected claim must not block relay disconnect")
}

// RunFederationResetKeepsRecurrence checks that a repeating task still repeats after a hub reset.
func RunFederationResetKeepsRecurrence(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "standups")
	require.NoError(t, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Standup", Author: "member"})
	require.NoError(t, err)
	_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID:    issue.ID,
		Recurrence: db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "member", Rule: "FREQ=DAILY", DTStart: "2027-02-01", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: issue.Title}},
	})
	require.NoError(t, err)
	before, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.NotNil(t, before.RecurrenceID)
	closeAndCreateNext := func(id int64) db.Event {
		t.Helper()
		_, events, _, err := store.CloseIssueWithEvents(ctx, id, "done", "member", "complete", nil)
		require.NoError(t, err)
		for _, event := range events {
			if event.Type == "issue.created" {
				return event
			}
		}
		t.Fatal("closing standup didn't create the next occurrence")
		return db.Event{}
	}
	original := closeAndCreateNext(issue.ID)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	_, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	hub, err := uid.New()
	require.NoError(t, err)
	event := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.created", "member", hub, 300, jsontext.Value(created.Payload))
	_, err = store.InsertRemoteEvent(ctx, project.ID, event)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	after, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, before.RecurrenceID, after.RecurrenceID)
	require.Equal(t, before.OccurrenceKey, after.OccurrenceKey)

	// Closing the first standup during replay fills the next date before the hub does.
	replacement := closeAndCreateNext(after.ID)
	event = dbtest.NewRemoteEvent(t, project, original.IssueUID, "issue.created", "member", hub, 301, jsontext.Value(original.Payload))
	_, err = store.InsertRemoteEvent(ctx, project.ID, event)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	replayed, err := store.IssueByUID(ctx, *original.IssueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Nil(t, replayed.RecurrenceID)
	next, err := store.IssueByUID(ctx, *replacement.IssueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, before.RecurrenceID, next.RecurrenceID)
	require.Equal(t, "2027-02-02", *next.OccurrenceKey)

	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	hasSavedLink := func() bool {
		t.Helper()
		for row, err := range store.ExportMeta(ctx) {
			require.NoError(t, err)
			if row.Key == db.FederationRecurrenceMetadataPrefix+project.UID+"."+issue.UID {
				return true
			}
		}
		return false
	}
	_, err = store.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "member", Force: true})
	require.NoError(t, err)
	require.True(t, hasSavedLink())
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "member"})
	require.NoError(t, err)
	require.False(t, hasSavedLink())
}

// RunFederationResetKeepsImportMappings checks that Beads import mappings for
// issues, comments, labels, and links survive a hub purge reset — including
// across multi-batch replay and a second reset mid-replay — so the next import
// stays idempotent instead of duplicating every task, comment, and link.
func RunFederationResetKeepsImportMappings(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-sync")
	require.NoError(t, err)

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{
		ProjectID: project.ID,
		Source:    "beads",
		Actor:     "importer",
		Items: []db.ImportItem{
			{
				ExternalID: "bd-1",
				Title:      "First imported task",
				Body:       "Task body",
				Author:     "alice",
				Status:     "open",
				CreatedAt:  base,
				UpdatedAt:  base,
				Labels:     []string{"backend"},
				Comments: []db.ImportComment{
					{ExternalID: "bd-c-1", Author: "alice", Body: "Initial note", CreatedAt: base.Add(time.Minute)},
				},
				Links: []db.ImportLink{
					{Type: "blocks", TargetExternalID: "bd-2"},
					{Type: "related", TargetExternalID: "bd-2"},
				},
			},
			{
				ExternalID: "bd-2",
				Title:      "Second imported task",
				Body:       "Blocked task",
				Author:     "bob",
				Status:     "open",
				CreatedAt:  base.Add(2 * time.Minute),
				UpdatedAt:  base.Add(2 * time.Minute),
				Labels:     []string{"frontend"},
			},
			{
				ExternalID: "bd-purged",
				Title:      "Task later purged on hub",
				Author:     "alice",
				Status:     "open",
				CreatedAt:  base.Add(3 * time.Minute),
				UpdatedAt:  base.Add(3 * time.Minute),
			},
		},
	}

	first, importEvents, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 3, first.Created)
	require.Equal(t, 1, first.Comments)
	require.Equal(t, 2, first.Links)

	// Without a reset, a repeat import is idempotent.
	repeat, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 0, repeat.Created)
	require.Equal(t, 3, repeat.Unchanged)
	require.Equal(t, 0, repeat.Comments)
	require.Equal(t, 0, repeat.Links)

	mapping1, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "bd-1")
	require.NoError(t, err)
	mapping2, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "bd-2")
	require.NoError(t, err)
	issue1, err := store.IssueByID(ctx, *mapping1.IssueID)
	require.NoError(t, err)
	issue2, err := store.IssueByID(ctx, *mapping2.IssueID)
	require.NoError(t, err)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)

	// Reset simulates a hub purge removing bd-purged and forcing a reload.
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	_, err = store.IssueByUID(ctx, issue1.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	hub, err := uid.New()
	require.NoError(t, err)
	replayFor := func(issueUID string, baseHLC int64) {
		t.Helper()
		hlc := baseHLC
		for _, ev := range importEvents {
			if ev.IssueUID == nil || *ev.IssueUID != issueUID {
				continue
			}
			remote := dbtest.NewRemoteEvent(t, project, ev.IssueUID, ev.Type, ev.Actor, hub, hlc, jsontext.Value(ev.Payload))
			if ev.RelatedIssueUID != nil {
				remote.RelatedIssueUID = ev.RelatedIssueUID
				remote.ContentHash, err = db.RemoteEventContentHash(remote)
				require.NoError(t, err)
			}
			_, err := store.InsertRemoteEvent(ctx, project.ID, remote)
			require.NoError(t, err)
			hlc++
		}
	}

	// Replay issue 1 first (without issue 2 yet, so links cannot materialize yet).
	replayFor(issue1.UID, 300)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))

	// A second reset arrives mid-replay before issue 2 has returned.
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))

	// Full replay brings back both remaining issues, comment, labels, and links.
	replayFor(issue1.UID, 400)
	replayFor(issue2.UID, 450)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))

	// Repeat Beads import for the two surviving tasks must stay idempotent.
	survivingBatch := batch
	survivingBatch.Items = batch.Items[:2]
	after, _, err := store.ImportBatch(ctx, survivingBatch)
	require.NoError(t, err)
	require.Equal(t, 0, after.Created, "re-importing after hub purge must not duplicate issues")
	require.Equal(t, 2, after.Unchanged)
	require.Equal(t, 0, after.Comments, "re-importing after hub purge must not duplicate comments")
	require.Equal(t, 0, after.Links, "re-importing after hub purge must not duplicate links")

	// Saved mapping metadata for the purged issue is cleaned up when the project is purged.
	hasSavedMappings := func() bool {
		t.Helper()
		for row, err := range store.ExportMeta(ctx) {
			require.NoError(t, err)
			if strings.HasPrefix(row.Key, db.FederationImportMappingMetadataPrefix+project.UID+".") {
				return true
			}
		}
		return false
	}
	require.True(t, hasSavedMappings(), "unmatched purged issue mapping stays saved until project retirement")
	_, err = store.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "member", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "member"})
	require.NoError(t, err)
	require.False(t, hasSavedMappings())
}
