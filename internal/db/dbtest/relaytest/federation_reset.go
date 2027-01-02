package relaytest

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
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
		ProjectID:         project.ID,
		Source:            "beads",
		Actor:             "importer",
		SourceOwnsContent: true,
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
				Body:       "sensitive purged content",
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

	// An overlapping import while saved mappings still await replay is refused
	// instead of duplicating issues.
	survivingBatch := batch
	survivingBatch.Items = batch.Items[:2]
	_, _, err = store.ImportBatch(ctx, survivingBatch)
	require.ErrorIs(t, err, db.ErrImportValidation)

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
	// Still mid-replay (issue 2 and links have not arrived), so overlapping import is still refused.
	_, _, err = store.ImportBatch(ctx, survivingBatch)
	require.ErrorIs(t, err, db.ErrImportValidation)

	// A second reset arrives mid-replay before issue 2 has returned.
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	bindingAfterReset, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)

	// Replay all surviving issues without completing baseline yet (simulating a
	// multi-page baseline where mapped issues fit on page 1): overlapping import
	// must STILL be refused until baseline completion runs.
	replayFor(issue1.UID, 400)
	replayFor(issue2.UID, 450)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 1, ReplayGeneration: bindingAfterReset.ReplayGeneration}),
		project.ID, 499))
	_, _, err = store.ImportBatch(ctx, survivingBatch)
	require.ErrorIs(t, err, db.ErrImportValidation, "overlapping import must stay blocked until baseline replay completes")

	// Completing the baseline pull discards any remaining unmatched mappings
	// (such as bd-purged's body) so purged content does not linger.
	sqlStore := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	hasSavedMappings := func() bool {
		t.Helper()
		var n int
		require.NoError(t, sqlStore.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&n))
		return n > 0
	}
	require.True(t, hasSavedMappings(), "unmatched purged issue mapping waits until baseline completes")
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bindingAfterReset.ReplayGeneration, ExpectedCursor: 500}),
		project.ID, 500))
	require.False(t, hasSavedMappings(), "completed baseline must discard purged issue mappings")

	// Assert restored mappings point at the materialized issues, comment, labels, and links.
	restoredMappings, err := store.ImportMappingsByProjectSource(ctx, project.ID, "beads")
	require.NoError(t, err)
	require.Len(t, restoredMappings, 7, "2 issues + 1 comment + 2 labels + 2 links must be restored")
	replayed1, err := store.IssueByUID(ctx, issue1.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	replayed2, err := store.IssueByUID(ctx, issue2.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	restored1, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "bd-1")
	require.NoError(t, err)
	require.Equal(t, replayed1.ID, *restored1.IssueID)
	restored2, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "bd-2")
	require.NoError(t, err)
	require.Equal(t, replayed2.ID, *restored2.IssueID)

	// Repeat Beads import for the two surviving tasks must stay idempotent.
	after, _, err := store.ImportBatch(ctx, survivingBatch)
	require.NoError(t, err)
	require.Equal(t, 0, after.Created, "re-importing after hub purge must not duplicate issues")
	require.Equal(t, 2, after.Unchanged)
	require.Equal(t, 0, after.Comments, "re-importing after hub purge must not duplicate comments")
	require.Equal(t, 0, after.Links, "re-importing after hub purge must not duplicate links")

	// Leaving while a reset is pending cleans up saved mappings.
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
	require.True(t, hasSavedMappings())
	_, err = store.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	require.False(t, hasSavedMappings())

	// Archiving while a reset is pending also cleans up saved mappings.
	archProject, err := store.CreateProject(ctx, "beads-archive-cleanup")
	require.NoError(t, err)
	archIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: archProject.ID, Title: "Archived task", Author: "alice"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "arch-1", ObjectType: "issue", ProjectID: archProject.ID, IssueID: &archIssue.ID,
	})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: archProject.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 44, HubProjectUID: archProject.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, archProject.ID, 1, 0))
	var archSaved int
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, archProject.ID).Scan(&archSaved))
	require.Equal(t, 1, archSaved)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archProject.ID, Force: true, Actor: "admin"})
	require.NoError(t, err)
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, archProject.ID).Scan(&archSaved))
	require.Zero(t, archSaved, "archiving a project must clear saved reset import mappings")

	runFederationResetRemovedLabelsAndLinks(t, store)
	runFederationResetCrossProjectLinkMappings(t, store)
	runFederationResetPendingStatusAndRestore(t, store)
	runFederationResetHeldPollAndClaimRetainedStatus(t, store)
	runFederationResetMoveMappingCollision(t, store)
	runFederationResetMoveOutRefused(t, store)
	runFederationResetLinkOwnerLeaveAndArchive(t, store)
}

func runFederationResetRemovedLabelsAndLinks(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-removed")
	require.NoError(t, err)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{
		ProjectID:         project.ID,
		Source:            "beads",
		Actor:             "importer",
		SourceOwnsContent: true,
		Items: []db.ImportItem{
			{
				ExternalID: "rm-1",
				Title:      "Task with removed label and link",
				Author:     "alice",
				Status:     "open",
				CreatedAt:  base,
				UpdatedAt:  base,
				Labels:     []string{"drop-me"},
				Links:      []db.ImportLink{{Type: "blocks", TargetExternalID: "rm-2"}},
			},
			{
				ExternalID: "rm-2",
				Title:      "Target task",
				Author:     "alice",
				Status:     "open",
				CreatedAt:  base.Add(time.Minute),
				UpdatedAt:  base.Add(time.Minute),
			},
		},
	}
	_, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 43, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))

	// Replay Page 1 with both issues + the label, then Page 2 removes the label.
	// Label ownership must wait for replay completion so a multi-page label
	// removal does not leave a stale label mapping behind.
	hub, err := uid.New()
	require.NoError(t, err)
	hlc := int64(600)
	var issue1UID string
	for _, ev := range events {
		if ev.Type != "issue.created" && ev.Type != "issue.labeled" {
			continue
		}
		if ev.Type == "issue.created" && issue1UID == "" && ev.IssueUID != nil {
			issue1UID = *ev.IssueUID
		}
		remote := dbtest.NewRemoteEvent(t, project, ev.IssueUID, ev.Type, ev.Actor, hub, hlc, jsontext.Value(ev.Payload))
		_, err := store.InsertRemoteEvent(ctx, project.ID, remote)
		require.NoError(t, err)
		hlc++
	}
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	// Page 2 removes "drop-me" before replay completes.
	unlabel := dbtest.NewRemoteEvent(t, project, &issue1UID, "issue.unlabeled", "alice", hub, hlc, jsontext.Value(`{"label":"drop-me"}`))
	_, err = store.InsertRemoteEvent(ctx, project.ID, unlabel)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	bRm, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bRm.ReplayGeneration, ExpectedCursor: 650}),
		project.ID, 650))

	// Removed label and removed link must NOT have restored mappings.
	mappings, err := store.ImportMappingsByProjectSource(ctx, project.ID, "beads")
	require.NoError(t, err)
	require.Len(t, mappings, 2, "only the two surviving issue mappings should be restored")
	for _, m := range mappings {
		require.Equal(t, "issue", m.ObjectType)
	}

	// Manually re-adding the label or link after replay completes must NOT regain
	// import ownership; a subsequent Beads import without them must preserve both.
	m1, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "rm-1")
	require.NoError(t, err)
	m2, err := store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "rm-2")
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, *m1.IssueID, "drop-me", "alice")
	require.NoError(t, err)
	_, err = store.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: *m1.IssueID, ToIssueID: *m2.IssueID, Type: "blocks", Author: "alice",
	})
	require.NoError(t, err)

	noLinkBatch := batch
	noLinkBatch.Items = []db.ImportItem{
		{ExternalID: "rm-1", Title: "Task with removed label and link", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base},
		batch.Items[1],
	}
	_, _, err = store.ImportBatch(ctx, noLinkBatch)
	require.NoError(t, err)
	labels, err := store.LabelsForIssue(ctx, *m1.IssueID)
	require.NoError(t, err)
	require.Contains(t, labels, "drop-me", "manually re-added label must not be deleted by a subsequent import")
	links, err := store.LinksByIssue(ctx, *m1.IssueID)
	require.NoError(t, err)
	require.Len(t, links, 1, "manually recreated link must not be deleted by a subsequent import")
}

func runFederationResetCrossProjectLinkMappings(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	projA, err := store.CreateProject(ctx, "beads-cross-a")
	require.NoError(t, err)
	projB, err := store.CreateProject(ctx, "beads-cross-b")
	require.NoError(t, err)

	issueA, evA, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projA.ID, Title: "A task", Author: "alice"})
	require.NoError(t, err)
	issueB, evB, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projB.ID, Title: "B task", Author: "alice"})
	require.NoError(t, err)
	link, evLink, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: issueA.ID, ToIssueID: issueB.ID, Type: "blocks", Author: "alice",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: issueA.ID,
		FromShortID: issueA.ShortID, FromUID: issueA.UID,
		ToShortID: issueB.ShortID, ToUID: issueB.UID,
		Actor: "alice",
	})
	require.NoError(t, err)
	baseTime := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "a-1", ObjectType: "issue",
		ProjectID: projA.ID, IssueID: &issueA.ID, SourceUpdatedAt: &baseTime,
	})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "a-1->b-1:blocks", ObjectType: "link",
		ProjectID: projA.ID, IssueID: &issueA.ID, LinkID: &link.ID,
	})
	require.NoError(t, err)

	for i, proj := range []db.Project{projA, projB} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: int64(50 + i), HubProjectUID: proj.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	// Reset both A and B, then replay and complete A BEFORE replaying B.
	require.NoError(t, store.ResetFederatedProject(ctx, projA.ID, 1, 0))
	require.NoError(t, store.ResetFederatedProject(ctx, projB.ID, 1, 0))

	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, projA.ID, dbtest.NewRemoteEvent(t, projA, &issueA.UID, evA.Type, evA.Actor, hub, 700, jsontext.Value(evA.Payload)))
	require.NoError(t, err)
	linkRemote := dbtest.NewRemoteEvent(t, projA, &issueA.UID, evLink.Type, evLink.Actor, hub, 701, jsontext.Value(evLink.Payload))
	linkRemote.RelatedIssueUID = &issueB.UID
	linkRemote.ContentHash, err = db.RemoteEventContentHash(linkRemote)
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, projA.ID, linkRemote)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, projA.ID))
	bA, err := store.FederationBindingByProject(ctx, projA.ID)
	require.NoError(t, err)
	bB, err := store.FederationBindingByProject(ctx, projB.ID)
	require.NoError(t, err)
	// Complete A BEFORE B replays: B must retain the cross-project link mapping
	// and keep overlapping imports on A blocked until B finishes rebuilding.
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bA.ReplayGeneration, ExpectedCursor: 702}),
		projA.ID, 702))

	dropLinkBatch := db.ImportBatchParams{
		ProjectID: projA.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true,
		Items: []db.ImportItem{
			{ExternalID: "a-1", Title: "A task", Author: "alice", Status: "open", CreatedAt: baseTime, UpdatedAt: baseTime.Add(time.Minute)},
		},
	}
	_, _, err = store.ImportBatch(ctx, dropLinkBatch)
	require.ErrorIs(t, err, db.ErrImportValidation, "imports on A must stay blocked while B still holds A's pending link mapping")

	_, err = store.InsertRemoteEvent(ctx, projB.ID, dbtest.NewRemoteEvent(t, projB, &issueB.UID, evB.Type, evB.Actor, hub, 703, jsontext.Value(evB.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, projB.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bB.ReplayGeneration, ExpectedCursor: 704}),
		projB.ID, 704))

	restoredLinkMapping, err := store.ImportMappingBySource(ctx, projA.ID, "beads", "link", "a-1->b-1:blocks")
	require.NoError(t, err)
	require.NotNil(t, restoredLinkMapping.LinkID)

	// Reverse simultaneous-reset order: reset B first, then A, and complete B
	// BEFORE A replays. A must retain and restore its cross-project link mapping.
	require.NoError(t, store.ResetFederatedProject(ctx, projB.ID, 2, 1))
	require.NoError(t, store.ResetFederatedProject(ctx, projA.ID, 2, 1))
	bBRev, err := store.FederationBindingByProject(ctx, projB.ID)
	require.NoError(t, err)
	bARev, err := store.FederationBindingByProject(ctx, projA.ID)
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, projB.ID, dbtest.NewRemoteEvent(t, projB, &issueB.UID, evB.Type, evB.Actor, hub, 705, jsontext.Value(evB.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, projB.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 2, ReplayGeneration: bBRev.ReplayGeneration, ExpectedCursor: 706}),
		projB.ID, 706))
	_, err = store.InsertRemoteEvent(ctx, projA.ID, dbtest.NewRemoteEvent(t, projA, &issueA.UID, evA.Type, evA.Actor, hub, 707, jsontext.Value(evA.Payload)))
	require.NoError(t, err)
	linkRemote2 := dbtest.NewRemoteEvent(t, projA, &issueA.UID, evLink.Type, evLink.Actor, hub, 708, jsontext.Value(evLink.Payload))
	linkRemote2.RelatedIssueUID = &issueB.UID
	linkRemote2.ContentHash, err = db.RemoteEventContentHash(linkRemote2)
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, projA.ID, linkRemote2)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, projA.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 2, ReplayGeneration: bARev.ReplayGeneration, ExpectedCursor: 709}),
		projA.ID, 709))
	restoredAfterReverse, err := store.ImportMappingBySource(ctx, projA.ID, "beads", "link", "a-1->b-1:blocks")
	require.NoError(t, err)
	require.NotNil(t, restoredAfterReverse.LinkID)

	// Resetting ONLY target project B (leaving A untouched) cascades the A->B
	// link row; overlapping imports on A must be blocked until B finishes, and
	// replaying B must restore A's link mapping so a later import can prune it.
	require.NoError(t, store.ResetFederatedProject(ctx, projB.ID, 3, 2))
	bB2, err := store.FederationBindingByProject(ctx, projB.ID)
	require.NoError(t, err)
	_, err = store.ImportMappingBySource(ctx, projA.ID, "beads", "link", "a-1->b-1:blocks")
	require.ErrorIs(t, err, db.ErrNotFound, "target reset cascades the cross-project link row")
	_, _, err = store.ImportBatch(ctx, dropLinkBatch)
	require.ErrorIs(t, err, db.ErrImportValidation, "target-project reset must block imports on the link owner project")
	_, err = store.InsertRemoteEvent(ctx, projB.ID, dbtest.NewRemoteEvent(t, projB, &issueB.UID, evB.Type, evB.Actor, hub, 710, jsontext.Value(evB.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, projB.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 3, ReplayGeneration: bB2.ReplayGeneration, ExpectedCursor: 711}),
		projB.ID, 711))
	restoredAfterTargetReset, err := store.ImportMappingBySource(ctx, projA.ID, "beads", "link", "a-1->b-1:blocks")
	require.NoError(t, err)
	require.NotNil(t, restoredAfterTargetReset.LinkID)

	// Once B finishes, a newer Beads import on A omitting the link prunes it.
	_, _, err = store.ImportBatch(ctx, dropLinkBatch)
	require.NoError(t, err)
	replayedA, err := store.IssueByUID(ctx, issueA.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	linksAfterPrune, err := store.LinksByIssue(ctx, replayedA.ID)
	require.NoError(t, err)
	require.Empty(t, linksAfterPrune, "restored cross-project link mapping must let a subsequent import prune the dropped link")
}

func runFederationResetPendingStatusAndRestore(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-status-reset")
	require.NoError(t, err)
	issue, createdEv, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Synced status task", Author: "alice"})
	require.NoError(t, err)
	_, closeEv, _, err := store.CloseIssue(ctx, issue.ID, "done", "alice", "finished", nil)
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "github:org/repo", ExternalID: "42", ObjectType: "issue",
		ProjectID: project.ID, IssueID: &issue.ID,
	})
	require.NoError(t, err)

	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	rawStatus, stamp, pending, locator := "closed", "2026-12-02T12:00:00Z", closeEv.UID, "42"
	_, err = sqlStore.ExecContext(ctx,
		`UPDATE import_mappings SET observed_status=$1, observed_status_at=$2, pending_event_uid=$3, remote_locator=$4 WHERE id=$5`,
		rawStatus, stamp, pending, locator, mapping.ID)
	require.NoError(t, err)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 60, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))

	// Snapshot mid-replay records before replay completes to verify ordinary
	// JSONL restore strips private status observation fields from saved meta.
	exportAll := func() []db.ImportRecord {
		t.Helper()
		var records []db.ImportRecord
		for rec, err := range store.ExportMeta(ctx) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportProjects(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportIssues(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportComments(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportIssueLabels(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportLinks(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportEvents(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportImportMappings(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportFederationBindings(ctx, db.ExportFilter{}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		for rec, err := range store.ExportFederationResetImportMappings(ctx, db.ExportFilter{IncludeDeleted: true}) {
			require.NoError(t, err)
			records = append(records, &rec)
		}
		return records
	}
	midReplayRecords := exportAll()

	// Replay ONLY issue.created (without closeEv), so pending_event_uid references
	// an event that reset deleted. Restoring must drop stale pending_event_uid so
	// subsequent JSONL restore does not fail validation.
	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, project.ID, dbtest.NewRemoteEvent(t, project, &issue.UID, createdEv.Type, createdEv.Actor, hub, 800, jsontext.Value(createdEv.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	bPending, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bPending.ReplayGeneration, ExpectedCursor: 801}),
		project.ID, 801))

	restored, err := store.ImportMappingBySource(ctx, project.ID, "github:org/repo", "issue", "42")
	require.NoError(t, err)
	var gotRaw, gotAt, gotPending, gotLocator sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT observed_status, CAST(observed_status_at AS TEXT), pending_event_uid, remote_locator FROM import_mappings WHERE id=$1`,
		restored.ID).Scan(&gotRaw, &gotAt, &gotPending, &gotLocator))
	require.False(t, gotPending.Valid, "stale pending_event_uid deleted by reset must be cleared")
	require.Equal(t, rawStatus, gotRaw.String)
	require.Equal(t, locator, gotLocator.String)

	// Full export + trusted JSONL restore must succeed (no invalid checkpoint error).
	postResetRecords := exportAll()
	require.NoError(t, store.ImportReplay(ctx, postResetRecords, db.ImportOptions{PreserveIssueSyncBindingEnabled: true}))

	// Ordinary JSONL restore of the mid-replay snapshot preserves the saved
	// external identity mapping (so finishing replay after restore still avoids
	// duplicate imports) while stripping instance-private status observations.
	require.NoError(t, store.ImportReplay(ctx, midReplayRecords, db.ImportOptions{PreserveIssueSyncBindingEnabled: false}))
	var midSaved int
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&midSaved))
	require.Equal(t, 1, midSaved)
	var midObs, midObsAt, midPending, midLoc sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT observed_status, observed_status_at, pending_event_uid, remote_locator FROM federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&midObs, &midObsAt, &midPending, &midLoc))
	require.False(t, midObs.Valid)
	require.False(t, midObsAt.Valid)
	require.False(t, midPending.Valid)
	require.False(t, midLoc.Valid)

	// Trusted JSONL restore of the mid-replay snapshot preserves both the saved
	// mapping and its status observations, and completing replay restores them.
	require.NoError(t, store.ImportReplay(ctx, midReplayRecords, db.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
	_, err = store.InsertRemoteEvent(ctx, project.ID, dbtest.NewRemoteEvent(t, project, &issue.UID, createdEv.Type, createdEv.Actor, hub, 800, jsontext.Value(createdEv.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	bAfterRestore, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bAfterRestore.ReplayGeneration, ExpectedCursor: 801}),
		project.ID, 801))
	restoredAfterMidBackup, err := store.ImportMappingBySource(ctx, project.ID, "github:org/repo", "issue", "42")
	require.NoError(t, err)
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT observed_status, CAST(observed_status_at AS TEXT), pending_event_uid, remote_locator FROM import_mappings WHERE id=$1`,
		restoredAfterMidBackup.ID).Scan(&gotRaw, &gotAt, &gotPending, &gotLocator))
	require.False(t, gotPending.Valid)
	require.Equal(t, rawStatus, gotRaw.String)
	require.Equal(t, locator, gotLocator.String)
}

func runFederationResetHeldPollAndClaimRetainedStatus(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "beads-claim-held")
	require.NoError(t, err)
	claimed, createdEv, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Claimed synced task", Author: "alice"})
	require.NoError(t, err)
	_, closeEv, _, err := store.CloseIssue(ctx, claimed.ID, "done", "alice", "closed", nil)
	require.NoError(t, err)
	purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Purged task", Author: "alice"})
	require.NoError(t, err)

	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "github:org/repo", ExternalID: "99", ObjectType: "issue",
		ProjectID: project.ID, IssueID: &claimed.ID,
	})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, claimed.ID, "removed-on-hub", "alice")
	require.NoError(t, err)
	removedLabel := "removed-on-hub"
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "claimed-99", ObjectType: "issue",
		ProjectID: project.ID, IssueID: &claimed.ID,
	})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "claimed-99:label:removed-on-hub", ObjectType: "label",
		ProjectID: project.ID, IssueID: &claimed.ID, Label: &removedLabel,
	})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "purged-99", ObjectType: "issue",
		ProjectID: project.ID, IssueID: &purged.ID,
	})
	require.NoError(t, err)

	// Retain both claimed (surviving) and purged (never returns) across reset
	// via active pending claims, while claimed's import_mapping holds
	// pending_event_uid referencing closeEv (which reset deletes).
	claim1, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: claimed.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "alice", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	purgedClaim, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: purged.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "alice", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	_ = purgedClaim

	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	_, err = sqlStore.ExecContext(ctx,
		`UPDATE import_mappings SET observed_status=$1, observed_status_at=$2, pending_event_uid=$3, remote_locator=$4 WHERE id=$5`,
		"closed", "2026-12-03T12:00:00Z", closeEv.UID, "99", mapping.ID)
	require.NoError(t, err)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://held-hub.example",
		HubProjectID: 70, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))

	// Immediately after reset (before replay finishes), stale pending_event_uid
	// and stale label mappings on the claim-retained issue must already be cleared
	// so a backup taken mid-reset restores cleanly.
	var midResetPending sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT pending_event_uid FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&midResetPending))
	require.False(t, midResetPending.Valid, "stale pending_event_uid must be cleared immediately during reset")
	_, err = store.ImportMappingBySource(ctx, project.ID, "beads", "label", "claimed-99:label:removed-on-hub")
	require.ErrorIs(t, err, db.ErrNotFound, "label mapping on claim-retained issue must be cleared during reset")

	// Replay claimed issue without closeEv or removed-on-hub on a full-size page
	// (no WithFederationBaselineComplete), then complete via a quiet held poll.
	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, project.ID, dbtest.NewRemoteEvent(t, project, &claimed.UID, createdEv.Type, createdEv.Actor, hub, 900, jsontext.Value(createdEv.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(ctx, project.ID, 901))

	// Still pending after an exact-limit page; quiet held poll must finish replay.
	bHeld, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.RecordFederationHeldPullSuccess(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{
			ReplayHorizonEventID: 1,
			ReplayGeneration:     bHeld.ReplayGeneration,
			ExpectedCursor:       901,
			RequireCursorMatch:   true,
		}),
		project.ID, time.Now().UTC()))

	var lingering int
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&lingering))
	require.Zero(t, lingering, "quiet held poll must clear purged mappings")
	// Purged issue's placeholder stays for its still-pending claim, but its live
	// import mapping must be removed so reimporting cannot update or leak it.
	_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedYes)
	require.NoError(t, err, "placeholder issue must stay alive for its pending claim")
	_, err = store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "purged-99")
	require.ErrorIs(t, err, db.ErrNotFound, "purged claim-retained placeholder must lose its live import mapping on completion")
	_, err = store.ImportMappingBySource(ctx, project.ID, "beads", "issue", "claimed-99")
	require.NoError(t, err, "surviving claim-retained issue must keep its live import mapping")
	var gotPending sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT pending_event_uid FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&gotPending))
	require.False(t, gotPending.Valid, "claim-retained mapping must have stale pending_event_uid cleared")
	_, err = store.ImportMappingBySource(ctx, project.ID, "beads", "label", "claimed-99:label:removed-on-hub")
	require.ErrorIs(t, err, db.ErrNotFound, "removed label mapping must stay absent after replay")

	// Manually re-adding removed-on-hub on the claim-retained issue must survive
	// a later Beads import that omits the label.
	_, err = store.AddLabel(ctx, claimed.ID, "removed-on-hub", "alice")
	require.NoError(t, err)
	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	res, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true,
		Items: []db.ImportItem{
			{ExternalID: "claimed-99", Title: "Claimed synced task", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base.Add(time.Minute)},
			{ExternalID: "after-held", Title: "After held poll", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Created)
	labels, err := store.LabelsByIssue(ctx, claimed.ID)
	require.NoError(t, err)
	labelNames := make([]string, 0, len(labels))
	for _, l := range labels {
		labelNames = append(labelNames, l.Label)
	}
	require.Contains(t, labelNames, "removed-on-hub", "manually re-added label on claim-retained issue must not be deleted by Beads import")

	// Overlapping pull started before a reset must not finalize the newer reset,
	// and rejecting a pending claim before the issue's replay page arrives must
	// not lose the surviving issue's saved import mapping.
	other, otherEv, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Replayed on first page", Author: "alice",
	})
	require.NoError(t, err)
	claim2, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: claimed.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "bob", ClientKind: "cli"},
		ClaimKind: "hard", Now: time.Now().UTC(),
	})
	require.NoError(t, err)

	// Start an earlier pull at horizon 1 before a newer reset advances to horizon 2.
	require.NoError(t, store.RecordFederationSyncPullStarted(ctx, project.ID, time.Now().UTC()))
	bBeforeReset, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 0))
	bGen1, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Greater(t, bGen1.ReplayGeneration, bBeforeReset.ReplayGeneration)
	require.NoError(t, store.RecordFederationSyncPullStarted(ctx, project.ID, time.Now().UTC()))

	// Page 1 replays only other (not claimed yet), while claimed is still a
	// claim-retained placeholder.
	otherRemote := dbtest.NewRemoteEvent(t, project, &other.UID, otherEv.Type, otherEv.Actor, hub, 950, jsontext.Value(otherEv.Payload))
	// A stale pull still at horizon 1 must be rejected atomically before insert.
	_, err = store.InsertRemoteEvent(db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 1, ReplayGeneration: bBeforeReset.ReplayGeneration}), project.ID, otherRemote)
	require.ErrorIs(t, err, db.ErrFederationReplayHorizonChanged)
	_, err = store.InsertRemoteEvent(db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 2, ReplayGeneration: bGen1.ReplayGeneration}), project.ID, otherRemote)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 2, ReplayGeneration: bGen1.ReplayGeneration}),
		project.ID, 1009))

	// The older pull finishing for horizon 1 must be rejected and NOT finalize the horizon-2 reset.
	require.ErrorIs(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bBeforeReset.ReplayGeneration, ExpectedCursor: 950}),
		project.ID, 950), db.ErrFederationReplayHorizonChanged)

	// A second overlapping reset at the SAME horizon 2 rewinds cursor to 9 and
	// increments replay_generation; all three stale pull shapes from bGen1 must
	// be rejected BEFORE modifying cursor or discarding saved mappings:
	// (a) empty poll advancing cursor 9 -> 12,
	// (b) full 1,000-event page advancing cursor 1009 -> 2009,
	// (c) final page attempting to insert and complete replay.
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 9))
	bGen2, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Greater(t, bGen2.ReplayGeneration, bGen1.ReplayGeneration)

	staleGuardCtx := db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 2, ReplayGeneration: bGen1.ReplayGeneration})
	require.ErrorIs(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(staleGuardCtx, db.FederationBaselineCompletion{ReplayHorizonEventID: 2, ReplayGeneration: bGen1.ReplayGeneration, ExpectedCursor: 12, RequireCursorMatch: true}),
		project.ID, 12), db.ErrFederationReplayHorizonChanged)
	require.ErrorIs(t, store.AdvanceFederationPullCursor(staleGuardCtx, project.ID, 2009), db.ErrFederationReplayHorizonChanged)
	_, err = store.InsertRemoteEvent(staleGuardCtx, project.ID, otherRemote)
	require.ErrorIs(t, err, db.ErrFederationReplayHorizonChanged)
	require.ErrorIs(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(staleGuardCtx, db.FederationBaselineCompletion{ReplayHorizonEventID: 2, ReplayGeneration: bGen1.ReplayGeneration, ExpectedCursor: 1009}),
		project.ID, 1015), db.ErrFederationReplayHorizonChanged)

	bAfterStale, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, int64(9), bAfterStale.PullCursorEventID, "stale same-horizon polls must not advance freshly reset cursor")
	var savedAfterSameHorizon int
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&savedAfterSameHorizon))
	require.Positive(t, savedAfterSameHorizon, "stale same-horizon pull must not discard saved mappings")

	// Rejecting ALL pending claims (leaving zero open claims) before claimed's
	// replay page arrives deletes the placeholder issue row on materialization;
	// saved mapping must still remain in federation_reset_import_mappings.
	require.NoError(t, store.RejectPendingClaim(ctx, claim1.RequestUID, "rejected alice mid-replay", time.Now().UTC()))
	require.NoError(t, store.RejectPendingClaim(ctx, claim2.RequestUID, "rejected bob mid-replay", time.Now().UTC()))
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	_, err = store.IssueByUID(ctx, claimed.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound, "placeholder must be pruned after last pending claim rejection")

	// Page 2 finally replays claimed under the current generation bGen2 and completes.
	claimedRemote := dbtest.NewRemoteEvent(t, project, &claimed.UID, createdEv.Type, createdEv.Actor, hub, 951, jsontext.Value(createdEv.Payload))
	currentGuardCtx := db.WithFederationReplayGuard(ctx, db.FederationReplayGuard{ReplayHorizonEventID: 2, ReplayGeneration: bGen2.ReplayGeneration})
	_, err = store.InsertRemoteEvent(currentGuardCtx, project.ID, claimedRemote)
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(currentGuardCtx, db.FederationBaselineCompletion{ReplayHorizonEventID: 2, ReplayGeneration: bGen2.ReplayGeneration, ExpectedCursor: 9}),
		project.ID, 951))

	// Reimporting claimed-99 must match the restored mapping with zero duplicates.
	afterReject, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: project.ID, Source: "beads", Actor: "importer", SourceOwnsContent: true,
		Items: []db.ImportItem{
			{ExternalID: "claimed-99", Title: "Claimed synced task", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base.Add(2 * time.Minute)},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 0, afterReject.Created)
	require.Equal(t, 1, afterReject.Updated+afterReject.Unchanged)
}

func runFederationResetMoveMappingCollision(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	src, err := store.CreateProject(ctx, "beads-move-src")
	require.NoError(t, err)
	dst, err := store.CreateProject(ctx, "beads-move-dst")
	require.NoError(t, err)
	srcIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Source imported task", Author: "alice"})
	require.NoError(t, err)
	dstIssue, dstEv, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dst.ID, Title: "Dest imported task", Author: "alice"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "shared-ext-1", ObjectType: "issue",
		ProjectID: src.ID, IssueID: &srcIssue.ID,
	})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "shared-ext-1", ObjectType: "issue",
		ProjectID: dst.ID, IssueID: &dstIssue.ID,
	})
	require.NoError(t, err)

	for i, proj := range []db.Project{src, dst} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://move-hub.example",
			HubProjectID: int64(80 + i), HubProjectUID: proj.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, store.ResetFederatedProject(ctx, dst.ID, 1, 0))

	// Moving an issue with a colliding external ID into a resetting destination
	// must be refused against saved reset mappings.
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: srcIssue.ID, FromProjectID: src.ID, ToProjectID: dst.ID,
		IfMatchRev: srcIssue.Revision, Actor: "alice",
	})
	var moveCollision *db.ProjectMergeImportMappingCollisionError
	require.ErrorAs(t, err, &moveCollision, "move into resetting project must reject saved import mapping collision")

	// Defense in depth: even if another live issue in dst claims the same
	// external ID before replay completes, completion must refuse to transfer
	// mapping ownership to a different issue.
	interloper, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dst.ID, Title: "Interloper", Author: "alice"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "shared-ext-1", ObjectType: "issue",
		ProjectID: dst.ID, IssueID: &interloper.ID,
	})
	require.NoError(t, err)
	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, dst.ID, dbtest.NewRemoteEvent(t, dst, &dstIssue.UID, dstEv.Type, dstEv.Actor, hub, 960, jsontext.Value(dstEv.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, dst.ID))
	bDst, err := store.FederationBindingByProject(ctx, dst.ID)
	require.NoError(t, err)
	err = store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bDst.ReplayGeneration, ExpectedCursor: 961}),
		dst.ID, 961)
	var restoreCollision *db.ProjectMergeImportMappingCollisionError
	require.ErrorAs(t, err, &restoreCollision, "completion must refuse to overwrite another issue's import mapping")
}

func runFederationResetLinkOwnerLeaveAndArchive(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	setupPair := func(prefix string, hubBase int64) (db.Project, db.Project) {
		t.Helper()
		owner, err := store.CreateProject(ctx, prefix+"-owner")
		require.NoError(t, err)
		target, err := store.CreateProject(ctx, prefix+"-target")
		require.NoError(t, err)
		ownerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: owner.ID, Title: "Owner task", Author: "alice"})
		require.NoError(t, err)
		targetIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "Target task", Author: "alice"})
		require.NoError(t, err)
		link, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: ownerIssue.ID, ToIssueID: targetIssue.ID, Type: "blocks", Author: "alice",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: ownerIssue.ID,
			FromShortID: ownerIssue.ShortID, FromUID: ownerIssue.UID,
			ToShortID: targetIssue.ShortID, ToUID: targetIssue.UID,
			Actor: "alice",
		})
		require.NoError(t, err)
		_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
			Source: "beads", ExternalID: prefix + "-link", ObjectType: "link",
			ProjectID: owner.ID, IssueID: &ownerIssue.ID, LinkID: &link.ID,
		})
		require.NoError(t, err)
		for i, proj := range []db.Project{owner, target} {
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://leave-hub.example",
				HubProjectID: hubBase + int64(i), HubProjectUID: proj.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
			})
			require.NoError(t, err)
		}
		require.NoError(t, store.ResetFederatedProject(ctx, target.ID, 1, 0))
		return owner, target
	}

	// Leaving federation clears cross-project link mappings owned by the
	// departing project even when stored under a still-resetting neighbor.
	ownerLeave, _ := setupPair("leave-cross", 90)
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	_, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: ownerLeave.ID, Source: "beads", Actor: "importer",
		Items: []db.ImportItem{{ExternalID: "leave-1", Title: "Blocked before leave", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base}},
	})
	require.ErrorIs(t, err, db.ErrImportValidation)
	_, err = store.LeaveFederationReplica(ctx, ownerLeave.ID)
	require.NoError(t, err)
	res, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: ownerLeave.ID, Source: "beads", Actor: "importer",
		Items: []db.ImportItem{{ExternalID: "leave-1", Title: "Allowed after leave", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Created)

	// Archiving the link owner also clears its saved cross-project rows under a
	// still-resetting neighbor so later restore/import is not blocked.
	ownerArch, targetArch := setupPair("arch-cross", 95)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: ownerArch.ID, Force: true, Actor: "admin"})
	require.NoError(t, err)
	sqlStore := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	var remaining int
	require.NoError(t, sqlStore.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=$1 AND owner_project_id=$2`,
		targetArch.ID, ownerArch.ID).Scan(&remaining))
	require.Zero(t, remaining, "archiving link owner must clear saved mappings under resetting neighbor")
}

func runFederationResetMoveOutRefused(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	src, err := store.CreateProject(ctx, "beads-move-out-src")
	require.NoError(t, err)
	dst, err := store.CreateProject(ctx, "beads-move-out-dst")
	require.NoError(t, err)
	srcIssue, srcEv, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: src.ID, Title: "Resetting task", Author: "alice"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "move-out-1", ObjectType: "issue",
		ProjectID: src.ID, IssueID: &srcIssue.ID,
	})
	require.NoError(t, err)

	for i, proj := range []db.Project{src, dst} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://move-out-hub.example",
			HubProjectID: int64(110 + i), HubProjectUID: proj.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, store.ResetFederatedProject(ctx, src.ID, 1, 0))
	bSrc, err := store.FederationBindingByProject(ctx, src.ID)
	require.NoError(t, err)

	// Replay the issue back into src while baseline replay is still incomplete
	// (saved import mappings are still pending in federation_reset_import_mappings).
	hub, err := uid.New()
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, src.ID, dbtest.NewRemoteEvent(t, src, &srcIssue.UID, srcEv.Type, srcEv.Actor, hub, 1100, jsontext.Value(srcEv.Payload)))
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, src.ID))
	replayed, err := store.IssueByUID(ctx, srcIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	for _, dryRun := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: replayed.ID, FromProjectID: src.ID, ToProjectID: dst.ID,
			IfMatchRev: replayed.Revision, Actor: "alice", DryRun: dryRun,
		})
		require.ErrorIs(t, err, db.ErrFederatedMoveResetInProgress, "move out of resetting project must be refused (dryRun=%v)", dryRun)
	}
	stillInSrc, err := store.IssueByUID(ctx, srcIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, src.ID, stillInSrc.ProjectID)

	// Also refuse moving an issue out of a project whose cross-project link
	// mapping is still pending under a resetting neighbor.
	owner, err := store.CreateProject(ctx, "beads-move-out-link-owner")
	require.NoError(t, err)
	neighbor, err := store.CreateProject(ctx, "beads-move-out-link-neighbor")
	require.NoError(t, err)
	ownerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: owner.ID, Title: "Link owner task", Author: "alice"})
	require.NoError(t, err)
	neighborIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: neighbor.ID, Title: "Neighbor task", Author: "alice"})
	require.NoError(t, err)
	link, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: ownerIssue.ID, ToIssueID: neighborIssue.ID, Type: "blocks", Author: "alice",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: ownerIssue.ID,
		FromShortID: ownerIssue.ShortID, FromUID: ownerIssue.UID,
		ToShortID: neighborIssue.ShortID, ToUID: neighborIssue.UID,
		Actor: "alice",
	})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "owner-link-1", ObjectType: "link",
		ProjectID: owner.ID, IssueID: &ownerIssue.ID, LinkID: &link.ID,
	})
	require.NoError(t, err)
	for i, proj := range []db.Project{owner, neighbor} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: proj.ID, Role: db.FederationRoleSpoke, HubURL: "https://move-out-hub.example",
			HubProjectID: int64(115 + i), HubProjectUID: proj.UID, ReplayHorizonEventID: 1, Actor: "member", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, store.ResetFederatedProject(ctx, neighbor.ID, 1, 0))
	ownerIssue, err = store.IssueByUID(ctx, ownerIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: ownerIssue.ID, FromProjectID: owner.ID, ToProjectID: dst.ID,
		IfMatchRev: ownerIssue.Revision, Actor: "alice",
	})
	require.ErrorIs(t, err, db.ErrFederatedMoveResetInProgress, "move out of link-owner project must be refused while neighbor reset holds its link mapping")

	// Once src's reset replay finishes, its mapping is restored and moving
	// the issue to dst succeeds while keeping the mapping attached in dst.
	require.NoError(t, store.AdvanceFederationPullCursor(
		db.WithFederationBaselineComplete(ctx, db.FederationBaselineCompletion{ReplayHorizonEventID: 1, ReplayGeneration: bSrc.ReplayGeneration, ExpectedCursor: 1101}),
		src.ID, 1101))
	movedOut, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: stillInSrc.ID, FromProjectID: src.ID, ToProjectID: dst.ID,
		IfMatchRev: stillInSrc.Revision, Actor: "alice",
	})
	require.NoError(t, err)
	require.Equal(t, dst.ID, movedOut.Issue.ProjectID)
	rehomed, err := store.ImportMappingBySource(ctx, dst.ID, "beads", "issue", "move-out-1")
	require.NoError(t, err)
	require.NotNil(t, rehomed.IssueID)
	require.Equal(t, movedOut.Issue.ID, *rehomed.IssueID)

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	res, _, err := store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: dst.ID, Source: "beads", Actor: "importer",
		Items: []db.ImportItem{{ExternalID: "move-out-1", Title: "Resetting task updated", Author: "alice", Status: "open", CreatedAt: base, UpdatedAt: base}},
	})
	require.NoError(t, err)
	require.Equal(t, 0, res.Created, "re-importing after completed reset and move must update rather than duplicate")
	require.Equal(t, 1, res.Updated+res.Unchanged)
}
