package sqlitestore

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/shortid"
	katauid "go.kenn.io/kata/internal/uid"
)

func moveEventPayload(t *testing.T, issue db.Issue, from, to db.Project, toShortID string, snapshot string) string {
	t.Helper()
	if snapshot != "" {
		return fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":%s}`,
			issue.UID, from.UID, issue.ShortID, to.UID, toShortID, snapshot)
	}
	return fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z"}`,
		issue.UID, from.UID, issue.ShortID, to.UID, toShortID)
}

func TestFederationIngestScopedMoveLeavesUntouchedSiblingsAlone(t *testing.T) {
	ctx := t.Context()
	d, source, moved := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	sourceSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	batchSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "batch-sibling", Author: "tester"})
	require.NoError(t, err)

	_, _, err = d.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.ID, Author: "tester", Body: "carried comment"})
	require.NoError(t, err)
	_, _, err = d.AddLabelAndEvent(ctx, moved.ID, db.LabelEventParams{EventType: "issue.labeled", Label: "carried-label", Actor: "tester"})
	require.NoError(t, err)

	// Mark untouched siblings with local projection drift that a full project
	// rebuild would overwrite back to their event-log titles.
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN (?,?)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	destShort, err := shortid.Derive(moved.UID, shortid.MinLength)
	require.NoError(t, err)
	snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, moved.UID, destShort, moved.Title)
	moveEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.moved", moveEventPayload(t, moved, source, dest, destShort, snapJSON), 9_000_000_000_010)
	updateEv := incrementalRemoteEvent(t, dest, batchSibling.UID, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"batch-updated"}`, batchSibling.UID), 9_000_000_000_011)

	result, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        dest.ID,
		SpokeInstanceUID: moveEv.OriginInstanceUID,
		EventFeatures:    db.IssueMoveEventFeature,
		Events: []db.FederationIngestEvent{
			{SourceEventID: 1, Event: moveEv},
			{SourceEventID: 2, Event: updateEv},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, result.Accepted)

	gotMoved, err := d.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, moved.ID, gotMoved.ID, "move must preserve local issue row ID")
	require.Equal(t, dest.ID, gotMoved.ProjectID)
	require.Equal(t, destShort, gotMoved.ShortID)

	comments, err := d.CommentsByIssue(ctx, gotMoved.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "carried comment", comments[0].Body)
	hasLabel, err := d.HasLabel(ctx, gotMoved.ID, "carried-label")
	require.NoError(t, err)
	require.True(t, hasLabel)

	gotBatch, err := d.IssueByUID(ctx, batchSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "batch-updated", gotBatch.Title)

	gotSourceSib, err := d.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title, "move ingest must not rebuild unrelated source issues")

	gotDestSib, err := d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title, "move ingest must not rebuild unrelated destination issues")
}

func TestFederationIngestAndClaimOnPreviouslyMovedIssueStayScoped(t *testing.T) {
	ctx := t.Context()
	d, source, issue := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	movedRes, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       issue.ID,
		FromProjectID: source.ID,
		ToProjectID:   dest.ID,
		IfMatchRev:    issue.Revision,
		Actor:         "tester",
	})
	require.NoError(t, err)

	destSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, destSibling.ID)
	require.NoError(t, err)

	// Verify optimistic preparation runs outside the writer lock even for an
	// issue with historical issue.moved events.
	attempts := 0
	d.federationIngestPrepared = func() {
		attempts++
		if attempts != 1 {
			return
		}
		writeCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, err := d.PatchProjectMetadata(writeCtx, db.PatchProjectMetadataIn{
			ProjectID: dest.ID, Actor: "tester", Patch: map[string]jsontext.Value{"concurrent": []byte(`true`)},
		})
		require.NoError(t, err, "edit on previously moved issue must prepare outside the writer lock")
	}

	editEv := incrementalRemoteEvent(t, dest, movedRes.Issue.UID, "issue.updated", fmt.Sprintf(`{"issue_uid":%q,"title":"after-move-edit"}`, movedRes.Issue.UID), 9_000_000_000_020)
	result, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        dest.ID,
		SpokeInstanceUID: editEv.OriginInstanceUID,
		EventFeatures:    db.IssueMoveEventFeature,
		Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: editEv}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.Accepted)
	require.Equal(t, 2, attempts)

	gotSib, err := d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSib.Title, "editing a previously moved issue must stay scoped")

	// Also verify MaterializeFederatedEvents (forwarded timed claim path) stays
	// scoped for the same previously moved issue.
	d.federationIngestPrepared = nil
	claimEv := incrementalRemoteEvent(t, dest, movedRes.Issue.UID, "issue.assigned", `{"owner":"worker","assignment_expires_on":"2026-11-03T04:00:00Z"}`, 9_000_000_000_030)
	_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{claimEv})
	require.NoError(t, err)
	require.NoError(t, d.MaterializeFederatedEvents(ctx, dest.ID, []string{claimEv.EventUID}))

	gotMoved, err := d.IssueByUID(ctx, movedRes.Issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "after-move-edit", gotMoved.Title)
	require.NotNil(t, gotMoved.Owner)
	require.Equal(t, "worker", *gotMoved.Owner)

	gotSib, err = d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSib.Title, "forwarded claim on previously moved issue must stay scoped")
}

func TestPulledMaterializationScopedMoveAndForeignEnvelopeLeavesSiblingsAlone(t *testing.T) {
	ctx := t.Context()
	d, source, _ := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	for _, project := range []db.Project{source, dest} {
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}

	sourceSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	batchSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "batch-sibling", Author: "tester"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN (?,?)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	movedUID, err := katauid.New()
	require.NoError(t, err)
	movedShort, err := shortid.Derive(movedUID, shortid.MinLength)
	require.NoError(t, err)

	// Simulate pulled page for dest carrying a foreign-project creation (stored in source)
	// alongside the move into dest and a sibling update in dest.
	createdPayload := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"born-in-source","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, movedUID, movedShort)
	createdEv := incrementalRemoteEvent(t, source, movedUID, "issue.created", createdPayload, 9_000_000_000_001)
	moveEv := incrementalRemoteEvent(t, dest, movedUID, "issue.moved",
		fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":%s}`, movedUID, source.UID, movedShort, dest.UID, movedShort, createdPayload),
		9_000_000_000_002)
	updateEv := incrementalRemoteEvent(t, dest, batchSibling.UID, "issue.updated",
		fmt.Sprintf(`{"issue_uid":%q,"title":"dest-batch-updated"}`, batchSibling.UID),
		9_000_000_000_003)

	_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{createdEv, moveEv, updateEv})
	require.NoError(t, err)

	applyCtx, resets := db.WithFederationMoveResetCapture(ctx)
	applyCtx = db.WithFederationPulledEventUIDs(applyCtx, []string{createdEv.EventUID, moveEv.EventUID, updateEv.EventUID})
	require.NoError(t, d.MaterializeFederatedEvents(applyCtx, dest.ID, []string{createdEv.EventUID, moveEv.EventUID, updateEv.EventUID}))

	gotMoved, err := d.IssueByUID(ctx, movedUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, dest.ID, gotMoved.ProjectID)
	require.Equal(t, "born-in-source", gotMoved.Title)

	gotBatch, err := d.IssueByUID(ctx, batchSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "dest-batch-updated", gotBatch.Title)

	// Pulled move must emit apply-time displacement resets rather than treating
	// pulled UIDs as atomically accepted hub moves.
	var resetProjects []int64
	for _, r := range resets.Resets {
		resetProjects = append(resetProjects, r.ProjectID)
	}
	require.Contains(t, resetProjects, source.ID)

	gotSourceSib, err := d.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title)

	gotDestSib, err := d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)
}

func TestPulledMaterializationScopedSnapshotRelocationLeavesSiblingsAlone(t *testing.T) {
	ctx := t.Context()
	d, source, held := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	for _, project := range []db.Project{source, dest} {
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}

	_, _, err = d.CreateComment(ctx, db.CreateCommentParams{IssueID: held.ID, Author: "tester", Body: "spoke-local discussion"})
	require.NoError(t, err)

	sourceSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN (?,?)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	snapEv := incrementalRemoteEvent(t, dest, held.UID, "issue.snapshot",
		fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"relocated-via-snapshot","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, held.UID, held.ShortID),
		9_000_000_000_010)
	_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{snapEv})
	require.NoError(t, err)

	applyCtx, resets := db.WithFederationMoveResetCapture(ctx)
	applyCtx = db.WithFederationPulledEventUIDs(applyCtx, []string{snapEv.EventUID})
	require.NoError(t, d.MaterializeFederatedEvents(applyCtx, dest.ID, []string{snapEv.EventUID}))

	gotHeld, err := d.IssueByUID(ctx, held.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, held.ID, gotHeld.ID)
	require.Equal(t, dest.ID, gotHeld.ProjectID)
	require.Equal(t, "relocated-via-snapshot", gotHeld.Title)

	comments, err := d.CommentsByIssue(ctx, gotHeld.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "spoke-local discussion", comments[0].Body)
	require.NotEmpty(t, resets.Resets)

	gotSourceSib, err := d.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title)

	gotDestSib, err := d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)
}

func TestFederationIngestScopedMoveMatchesFullRebuildReference(t *testing.T) {
	ctx := t.Context()
	d, source, moved := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	// Create a short-ID collision in dest by inserting an unrelated issue with
	// the same 4-character suffix as moved.
	movedSuffix, err := shortid.Derive(moved.UID, shortid.MinLength)
	require.NoError(t, err)
	colliderUID := "01C0000000000000000000" + moved.UID[22:]
	colliderEv := incrementalRemoteEvent(t, dest, colliderUID, "issue.created",
		fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"collider","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, colliderUID, movedSuffix),
		9_000_000_000_001)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        dest.ID,
		SpokeInstanceUID: colliderEv.OriginInstanceUID,
		Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: colliderEv}},
	})
	require.NoError(t, err)

	reference := cloneIncrementalStore(t, d)

	snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, moved.UID, movedSuffix, moved.Title)
	moveEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.moved", moveEventPayload(t, moved, source, dest, movedSuffix, snapJSON), 9_000_000_000_010)
	params := db.FederationIngestParams{
		ProjectID:        dest.ID,
		SpokeInstanceUID: moveEv.OriginInstanceUID,
		EventFeatures:    db.IssueMoveEventFeature,
		Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: moveEv}},
	}
	res, err := d.IngestFederationEvents(ctx, params)
	require.NoError(t, err)
	require.Equal(t, 1, res.Accepted)

	refRes, err := ingestFullRebuildReference(ctx, reference, params)
	require.NoError(t, err)
	require.Equal(t, 1, refRes.Accepted)

	for _, projectID := range []int64{source.ID, dest.ID} {
		require.Equal(t, federationProjectionRows(t, reference, projectID), federationProjectionRows(t, d, projectID), "project %d must match full rebuild", projectID)
	}
	gotMoved, err := d.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Greater(t, len(gotMoved.ShortID), len(movedSuffix), "short ID must extend past destination collision")
}

func TestFederationIngestLargeBatchOver500UIDsStaysScoped(t *testing.T) {
	ctx := t.Context()
	d, p, untouched := incrementalTestStore(t)
	_, err := d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, untouched.ID)
	require.NoError(t, err)

	const count = 520
	events := make([]db.FederationIngestEvent, count)
	for i := range count {
		uid, err := katauid.New()
		require.NoError(t, err)
		short, err := shortid.Derive(uid, shortid.MinLength)
		require.NoError(t, err)
		ev := incrementalRemoteEvent(t, p, uid, "issue.created",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"item-%d","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, uid, short, i),
			9_000_000_000_000+int64(i))
		events[i] = db.FederationIngestEvent{SourceEventID: int64(i + 1), Event: ev}
	}
	res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        p.ID,
		SpokeInstanceUID: events[0].Event.OriginInstanceUID,
		Events:           events,
	})
	require.NoError(t, err)
	require.Equal(t, count, res.Accepted)

	got, err := d.IssueByUID(ctx, untouched.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", got.Title, "batches over 500 UIDs must stay scoped and not rebuild unrelated issues")
}

func TestAcknowledgeFederationPushSupersededSnapshotsStayScoped(t *testing.T) {
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "ack.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	project, err := d.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	waitingIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "waiting-local", Author: "alice"})
	require.NoError(t, err)
	heldIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "held-local", Author: "alice"})
	require.NoError(t, err)
	untouchedIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-original", Author: "alice"})
	require.NoError(t, err)

	adopted, err := d.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "operator",
	})
	require.NoError(t, err)

	snapshots, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"issue.snapshot"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, snapshots, 3)
	snapByIssue := map[string]db.Event{}
	for _, snap := range snapshots {
		require.NotNil(t, snap.IssueUID)
		snapByIssue[*snap.IssueUID] = snap
	}
	waitingSnap := snapByIssue[waitingIssue.UID]
	heldSnap := snapByIssue[heldIssue.UID]

	editedTitle := "waiting-edited"
	_, editEv, _, err := d.EditIssue(ctx, db.EditIssueParams{IssueID: waitingIssue.ID, Title: &editedTitle, Actor: "alice"})
	require.NoError(t, err)
	require.NotNil(t, editEv)

	// Mark an unrelated issue with local projection drift to detect full rebuilds.
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, untouchedIssue.ID)
	require.NoError(t, err)

	// Pull brings the hub's copy of heldIssue.
	otherHome, err := katauid.New()
	require.NoError(t, err)
	remoteUID, err := katauid.New()
	require.NoError(t, err)
	payload := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(heldSnap.Payload), &payload))
	payload["title"] = "hub-copy"
	rawPayload, err := json.Marshal(payload)
	require.NoError(t, err)
	remote := db.RemoteEvent{
		EventUID:          remoteUID,
		OriginInstanceUID: otherHome,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &heldIssue.UID,
		Type:              "issue.snapshot",
		Actor:             "operator",
		Payload:           jsontext.Value(rawPayload),
		HLCPhysicalMS:     heldSnap.HLCPhysicalMS,
		HLCCounter:        heldSnap.HLCCounter,
		CreatedAt:         heldSnap.CreatedAt,
	}
	signRemoteEvent(t, &remote)
	_, err = d.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{remote})
	require.NoError(t, err)

	// Waiting snapshot has no replacement creation yet, so nothing is deleted.
	err = d.AcknowledgeFederationPush(ctx, project.ID, editEv.ID, []string{waitingSnap.UID, heldSnap.UID})
	require.ErrorIs(t, err, db.ErrFederationPushAwaitsPull)
	binding, err := d.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, adopted.Binding.PushCursorEventID, binding.PushCursorEventID)

	// Acknowledging heldSnap deletes it, rebuilds heldIssue, emits one reset,
	// and leaves untouchedIssue alone.
	shown, err := d.MaxEventID(ctx)
	require.NoError(t, err)
	for round := range 2 {
		publishCtx, published := db.WithFederationMoveResetCapture(ctx)
		require.NoError(t, d.AcknowledgeFederationPush(publishCtx, project.ID, editEv.ID, []string{heldSnap.UID, editEv.UID}))
		cursor, err := d.MaxEventID(ctx)
		require.NoError(t, err)
		require.Greater(t, cursor, shown)
		if round == 0 {
			require.Equal(t, []db.FederationProjectReset{{ProjectID: project.ID, EventID: cursor}}, published.Resets)
		} else {
			require.Empty(t, published.Resets)
		}
		gotHeld, err := d.IssueByUID(ctx, heldIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "hub-copy", gotHeld.Title)

		gotUntouched, err := d.IssueByUID(ctx, untouchedIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title, "round %d must not rebuild unrelated issues", round)
	}
}

func TestFederationIngestRepeatedAdoptionSnapshotDeltasStayScoped(t *testing.T) {
	ctx := t.Context()
	d, project, winnerIssue := incrementalTestStore(t)
	loserIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "loser-hub", Author: "tester"})
	require.NoError(t, err)
	untouchedIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-hub", Author: "tester"})
	require.NoError(t, err)
	peerIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "peer-hub", Author: "tester"})
	require.NoError(t, err)

	// Record local drift on an unrelated sibling before ingesting repeated snapshots.
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, untouchedIssue.ID)
	require.NoError(t, err)

	spokeUID, err := katauid.New()
	require.NoError(t, err)
	enrollment, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeUID, ProjectID: &project.ID, Actor: "tester",
		Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)

	newerAt := winnerIssue.UpdatedAt.Add(2 * time.Minute).UTC().Format(db.EventTimestampFormat)
	olderAt := loserIssue.UpdatedAt.Add(-2 * time.Minute).UTC().Format(db.EventTimestampFormat)
	winSnap := db.RemoteEvent{
		EventUID:          mustNewUID(t),
		OriginInstanceUID: spokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &winnerIssue.UID,
		Type:              "issue.snapshot",
		Actor:             "tester",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"uid":%q,"short_id":%q,"title":"winner-from-spoke","body":"new body","author":"tester","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":%q,"author":"tester","created_at":%q}],"created_at":"2026-05-23T11:00:00.000Z","updated_at":%q}`,
			winnerIssue.UID, winnerIssue.ShortID, peerIssue.UID, newerAt, newerAt)),
		HLCPhysicalMS: 9_000_000_000_100,
		CreatedAt:     time.Date(2026, 5, 23, 12, 2, 0, 0, time.UTC),
	}
	signRemoteEvent(t, &winSnap)

	loseSnap := db.RemoteEvent{
		EventUID:          mustNewUID(t),
		OriginInstanceUID: spokeUID,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		IssueUID:          &loserIssue.UID,
		Type:              "issue.snapshot",
		Actor:             "tester",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"uid":%q,"short_id":%q,"title":"loser-from-spoke","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z","updated_at":%q}`,
			loserIssue.UID, loserIssue.ShortID, olderAt)),
		HLCPhysicalMS: 9_000_000_000_100,
		CreatedAt:     time.Date(2026, 5, 23, 12, 2, 0, 0, time.UTC),
	}
	signRemoteEvent(t, &loseSnap)

	res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
		EventFeatures:                    db.SupportedEventFeatures,
		ProjectID:                        project.ID,
		FederationEnrollmentID:           enrollment.Enrollment.ID,
		SpokeInstanceUID:                 spokeUID,
		BoundActor:                       "tester",
		AllowSnapshotAuthorPreservation:  true,
		AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
		AdoptionBaselineEndSourceEventID: 2,
		Events: []db.FederationIngestEvent{
			{SourceEventID: 1, Event: winSnap},
			{SourceEventID: 2, Event: loseSnap},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Accepted)
	require.Equal(t, 1, res.Duplicates)
	require.ElementsMatch(t, []string{winSnap.EventUID, loseSnap.EventUID}, res.SupersededEventUIDs)

	gotWinner, err := d.IssueByUID(ctx, winnerIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "winner-from-spoke", gotWinner.Title)
	require.Equal(t, "new body", gotWinner.Body)
	links, err := d.LinksByIssue(ctx, gotWinner.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	require.Equal(t, peerIssue.ID, links[0].ToIssueID)
	require.Equal(t, "blocks", links[0].Type)

	gotLoser, err := d.IssueByUID(ctx, loserIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "loser-hub", gotLoser.Title)

	gotUntouched, err := d.IssueByUID(ctx, untouchedIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotUntouched.Title, "repeated adoption snapshot deltas must stay scoped")
}

func TestAcceptRelayDeliveriesStaysScopedForIssuesAndCron(t *testing.T) {
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "relay.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	project, err := d.CreateProject(ctx, "relay-scoped-project")
	require.NoError(t, err)
	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	//nolint:gosec // Synthetic test credential for an in-memory store.
	parent, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "relay-scoped-parent-token", Actor: "relay-member", AdminActor: "admin"})
	require.NoError(t, err)
	peer := mustNewUID(t)
	//nolint:gosec // Synthetic test credential for an in-memory store.
	grant, err := d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer,
		ProtocolVersion: db.RelayProtocolVersion, Token: "relay-scoped-leaf-token",
	})
	require.NoError(t, err)

	untouched, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-original", Author: "relay-member"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, untouched.ID)
	require.NoError(t, err)

	seal := func(event db.RemoteEvent, seq int64) db.RelayEnvelope {
		t.Helper()
		body, err := db.EncodeRelaySourceEvent(event)
		require.NoError(t, err)
		env, err := db.SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
			ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), SenderInstanceUID: peer,
			ReceiverInstanceUID: d.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch,
			Sequence: seq, Stream: db.RelayStreamEvent, Path: []string{peer},
			SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body,
		})
		require.NoError(t, err)
		return env
	}

	writeCtx := db.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: d.InstanceUID(), PrivateKey: private}, "relay-member")

	// Part 1: Issue-only relay batch must stay scoped and resolve local issue IDs.
	relayedUID := mustNewUID(t)
	relayedShort, err := shortid.Derive(relayedUID, shortid.MinLength)
	require.NoError(t, err)
	commentUID := mustNewUID(t)
	createdEv := db.RemoteEvent{
		EventUID: mustNewUID(t), OriginInstanceUID: peer, ProjectUID: project.UID, ProjectName: project.Name,
		IssueUID: &relayedUID, Type: "issue.created", Actor: "relay-member",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"uid":%q,"short_id":%q,"title":"relayed-issue","body":"","author":"relay-member","status":"open","metadata":{},"labels":["relayed"],"created_at":"2026-05-23T12:00:00.000Z"}`,
			relayedUID, relayedShort)),
		HLCPhysicalMS: 9_000_000_000_500, CreatedAt: time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	}
	signRemoteEvent(t, &createdEv)
	commentEv := db.RemoteEvent{
		EventUID: mustNewUID(t), OriginInstanceUID: peer, ProjectUID: project.UID, ProjectName: project.Name,
		IssueUID: &relayedUID, Type: "issue.commented", Actor: "relay-member",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"comment_uid":%q,"author":"relay-member","body":"relayed-comment","created_at":"2026-05-23T12:01:00.000Z"}`,
			commentUID)),
		HLCPhysicalMS: 9_000_000_000_501, CreatedAt: time.Date(2026, 5, 23, 12, 1, 0, 0, time.UTC),
	}
	signRemoteEvent(t, &commentEv)

	accepted, err := d.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
		Stream:    db.RelayStreamEvent,
		Envelopes: []db.RelayEnvelope{seal(createdEv, 1), seal(commentEv, 2)},
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), accepted.Through)

	gotRelayed, err := d.IssueByUID(ctx, relayedUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "relayed-issue", gotRelayed.Title)
	for _, ev := range accepted.InsertedEvents {
		require.NotNil(t, ev.IssueID)
		require.Equal(t, gotRelayed.ID, *ev.IssueID)
	}
	gotUntouched, err := d.IssueByUID(ctx, untouched.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotUntouched.Title, "issue relay delivery must not rebuild unrelated issues")

	// Part 2: Cron-only relay batch must materialize cron definitions without rebuilding issues.
	jobUID := mustNewUID(t)
	jobEv := db.RemoteEvent{
		EventUID: mustNewUID(t), OriginInstanceUID: peer, ProjectUID: project.UID, ProjectName: project.Name,
		Type: "cron.job.created", Actor: "relay-member",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"uid":%q,"project_uid":%q,"name":"relayed-job","author":"relay-member","created_at":"2026-05-23T12:02:00Z","updated_at":"2026-05-23T12:02:00Z","definition":{"version":1,"kind":"job","enabled":false,"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"execute","prompt":"synthetic"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}}`,
			jobUID, project.UID)),
		HLCPhysicalMS: 9_000_000_000_600, CreatedAt: time.Date(2026, 5, 23, 12, 2, 0, 0, time.UTC),
	}
	signRemoteEvent(t, &jobEv)

	cronAccepted, err := d.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
		Stream:    db.RelayStreamEvent,
		After:     2,
		Envelopes: []db.RelayEnvelope{seal(jobEv, 3)},
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), cronAccepted.Through)

	job, err := (crondb.CronSQL{Query: d}).Job(ctx, project.ID, jobUID)
	require.NoError(t, err)
	require.Equal(t, "relayed-job", job.Name)

	gotUntouched, err = d.IssueByUID(ctx, untouched.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotUntouched.Title, "cron-only relay delivery must not rebuild unrelated issues")
}

func mustNewUID(t *testing.T) string {
	t.Helper()
	id, err := katauid.New()
	require.NoError(t, err)
	return id
}

func signRemoteEvent(t *testing.T, ev *db.RemoteEvent) {
	t.Helper()
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		Payload:           ev.Payload,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format(sqliteTimeFormat),
	})
	require.NoError(t, err)
	ev.ContentHash = hash
}

func TestPulledMaterializationMoveOnSourceReconcilesDestScoped(t *testing.T) {
	ctx := t.Context()
	d, source, moved := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	for _, project := range []db.Project{source, dest} {
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}

	sourceSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)

	reference := cloneIncrementalStore(t, d)

	// Mark untouched siblings on d after cloning reference so we verify both
	// untouched-sibling preservation and exact equivalence to full rebuild.
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN (?,?)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	destShort, err := shortid.Derive(moved.UID, shortid.MinLength)
	require.NoError(t, err)
	snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, moved.UID, destShort, moved.Title)
	// A move event always carries to_project_uid as its envelope ProjectUID,
	// even when pulled through the source project's stream.
	moveEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.moved", moveEventPayload(t, moved, source, dest, destShort, snapJSON), 9_000_000_000_010)
	_, err = d.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
	require.NoError(t, err)
	applyCtx := db.WithFederationPulledEventUIDs(ctx, []string{moveEv.EventUID})
	require.NoError(t, d.MaterializeFederatedEvents(applyCtx, source.ID, []string{moveEv.EventUID}))

	gotMoved, err := d.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, moved.ID, gotMoved.ID)
	require.Equal(t, dest.ID, gotMoved.ProjectID)

	gotSourceSib, err := d.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title)
	gotDestSib, err := d.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)

	// Reset synthetic drift and compare full projection rows against full rebuild.
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='source-sibling' WHERE id=?`, sourceSibling.ID)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE issues SET title='dest-sibling' WHERE id=?`, destSibling.ID)
	require.NoError(t, err)

	_, err = reference.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
	require.NoError(t, err)
	require.NoError(t, reference.MaterializeFederatedProject(applyCtx, source.ID))
	for _, projectID := range []int64{source.ID, dest.ID} {
		require.Equal(t, federationProjectionRows(t, reference, projectID), federationProjectionRows(t, d, projectID), "project %d must match full rebuild", projectID)
	}
}

func TestPulledMaterializationParkedMoveParksIssueAndCleansLinksScoped(t *testing.T) {
	ctx := t.Context()
	d, source, parked := incrementalTestStore(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: source.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: source.ID, HubProjectUID: source.UID, Enabled: true, PushEnabled: true, Actor: "tester",
	})
	require.NoError(t, err)

	linkedSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "linked-sibling", Author: "tester"})
	require.NoError(t, err)
	untouchedSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "untouched-sibling", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: parked.ID, ToIssueID: linkedSibling.ID, Type: "blocks", Author: "tester",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: parked.ID,
		FromShortID: parked.ShortID, FromUID: parked.UID,
		ToShortID: linkedSibling.ShortID, ToUID: linkedSibling.UID,
		Actor: "tester",
	})
	require.NoError(t, err)

	reference := cloneIncrementalStore(t, d)

	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=?`, untouchedSibling.ID)
	require.NoError(t, err)

	unjoinedDest := db.Project{UID: mustNewUID(t), Name: "unjoined-project"}
	snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, parked.UID, parked.ShortID, parked.Title)
	moveEv := incrementalRemoteEvent(t, unjoinedDest, parked.UID, "issue.moved", moveEventPayload(t, parked, source, unjoinedDest, parked.ShortID, snapJSON), 9_000_000_000_020)

	_, err = d.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
	require.NoError(t, err)
	applyCtx := db.WithFederationPulledEventUIDs(ctx, []string{moveEv.EventUID})
	require.NoError(t, d.MaterializeFederatedEvents(applyCtx, source.ID, []string{moveEv.EventUID}))

	placeholder, err := d.ProjectByUID(ctx, unjoinedDest.UID)
	require.NoError(t, err)
	require.NotNil(t, placeholder.DeletedAt, "unjoined destination must stay parked as a deleted placeholder project")
	retained, err := d.IsFederationRetainedProject(ctx, placeholder.UID)
	require.NoError(t, err)
	require.True(t, retained)
	gotParked, err := d.IssueByUID(ctx, parked.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, placeholder.ID, gotParked.ProjectID, "parked move must rehome issue into the retained placeholder")

	gotUntouched, err := d.IssueByUID(ctx, untouchedSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotUntouched.Title, "parked move must leave unrelated siblings untouched")

	_, err = d.ExecContext(ctx, `UPDATE issues SET title='untouched-sibling' WHERE id=?`, untouchedSibling.ID)
	require.NoError(t, err)
	_, err = reference.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
	require.NoError(t, err)
	require.NoError(t, reference.MaterializeFederatedProject(applyCtx, source.ID))
	require.Equal(t, federationProjectionRows(t, reference, source.ID), federationProjectionRows(t, d, source.ID))
}

func TestMaterializeFederatedEventsRematchConsistentAcrossPulledSubsets(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		kind string
	}{
		{name: "fast_path", kind: "edit"},
		{name: "scoped_moves", kind: "move"},
		{name: "full_replay", kind: "project_and_move"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, p, existing := incrementalTestStore(t)
			dest, err := d.CreateProject(ctx, "dest-rematch")
			require.NoError(t, err)
			for _, project := range []db.Project{p, dest} {
				_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
					HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
				})
				require.NoError(t, err)
			}

			var echoEventID int64
			var echoEventUID string
			require.NoError(t, d.QueryRowContext(ctx, `SELECT id, uid FROM events WHERE issue_id = ? ORDER BY id ASC LIMIT 1`, existing.ID).Scan(&echoEventID, &echoEventUID))

			var remoteBatch []db.RemoteEvent
			switch tc.kind {
			case "edit":
				remoteBatch = []db.RemoteEvent{
					incrementalRemoteEvent(t, p, existing.UID, "issue.updated", `{"title":"updated-rematch"}`, 9_000_000_000_030),
				}
			case "move":
				destShort, err := shortid.Derive(existing.UID, shortid.MinLength)
				require.NoError(t, err)
				snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, existing.UID, destShort, existing.Title)
				remoteBatch = []db.RemoteEvent{
					incrementalRemoteEvent(t, dest, existing.UID, "issue.moved", moveEventPayload(t, existing, p, dest, destShort, snapJSON), 9_000_000_000_031),
				}
			case "project_and_move":
				destShort, err := shortid.Derive(existing.UID, shortid.MinLength)
				require.NoError(t, err)
				snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, existing.UID, destShort, existing.Title)
				remoteBatch = []db.RemoteEvent{
					incrementalRemoteEvent(t, dest, existing.UID, "issue.moved", moveEventPayload(t, existing, p, dest, destShort, snapJSON), 9_000_000_000_031),
					incrementalRemoteEvent(t, p, "", "project.updated", `{"metadata":{"rematch":"yes"}}`, 9_000_000_000_032),
				}
			}
			_, err = d.InsertRemoteEvents(ctx, p.ID, remoteBatch)
			require.NoError(t, err)

			lastUID := remoteBatch[len(remoteBatch)-1].EventUID
			var pulledID int64
			require.NoError(t, d.QueryRowContext(ctx, `SELECT id FROM events WHERE uid = ?`, lastUID).Scan(&pulledID))
			require.Less(t, echoEventID, pulledID)

			materializeUIDs := []string{echoEventUID}
			for _, ev := range remoteBatch {
				materializeUIDs = append(materializeUIDs, ev.EventUID)
			}

			// Even when FederationPulledEventUIDs names only the last newly pulled
			// event, MaterializeFederatedEvents consistently records rematch across
			// every event UID materialized (including repaired echoes).
			applyCtx := db.WithFederationPulledEventUIDs(ctx, []string{lastUID})
			require.NoError(t, d.MaterializeFederatedEvents(applyCtx, p.ID, materializeUIDs))

			from, through, _, ok, err := d.MCPEventsRematch(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			require.LessOrEqual(t, from, echoEventID, "rematch range must include repaired echo consistently")
			require.GreaterOrEqual(t, through, pulledID, "rematch range must include pulled event")
		})
	}
}

func rehashRemoteEvent(t testing.TB, ev db.RemoteEvent) db.RemoteEvent {
	t.Helper()
	hash, err := db.EventContentHash(db.EventHashInput{
		UID: ev.EventUID, OriginInstanceUID: ev.OriginInstanceUID, ProjectUID: ev.ProjectUID, ProjectName: ev.ProjectName,
		IssueUID: ev.IssueUID, RelatedIssueUID: ev.RelatedIssueUID, Type: ev.Type, Actor: ev.Actor,
		Payload: ev.Payload, HLCPhysicalMS: ev.HLCPhysicalMS, HLCCounter: ev.HLCCounter,
		CreatedAt: ev.CreatedAt.UTC().Format(sqliteTimeFormat),
	})
	require.NoError(t, err)
	ev.ContentHash = hash
	return ev
}

func TestAcknowledgeSupersededFederationSnapshotsReturnsAffectedIssueUIDs(t *testing.T) {
	ctx := t.Context()
	d, p, first := incrementalTestStore(t)
	second, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "second", Author: "tester"})
	require.NoError(t, err)

	// Insert two local-origin adoption snapshots alongside existing issue.created rows
	// so AcknowledgeSupersededFederationSnapshots can delete them.
	snap1 := incrementalRemoteEvent(t, p, first.UID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"first-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}`, first.UID, first.ShortID), 9_000_000_000_040)
	snap1.OriginInstanceUID = d.InstanceUID()
	snap1 = rehashRemoteEvent(t, snap1)
	snap2 := incrementalRemoteEvent(t, p, second.UID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"second-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}`, second.UID, second.ShortID), 9_000_000_000_041)
	snap2.OriginInstanceUID = d.InstanceUID()
	snap2 = rehashRemoteEvent(t, snap2)
	_, err = d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{snap1, snap2})
	require.NoError(t, err)

	tx, err := d.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	res, err := feddb.AcknowledgeSupersededFederationSnapshots(ctx, tx, p.ID, d.InstanceUID(), []string{snap1.EventUID, snap2.EventUID, "missing-event-uid"})
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Deleted)
	require.False(t, res.FullScope)
	require.ElementsMatch(t, []string{first.UID, second.UID}, res.IssueUIDs)

	// Calling again is a no-op with zero deleted rows and empty scope.
	again, err := feddb.AcknowledgeSupersededFederationSnapshots(ctx, tx, p.ID, d.InstanceUID(), []string{snap1.EventUID, snap2.EventUID})
	require.NoError(t, err)
	require.Zero(t, again.Deleted)
	require.False(t, again.FullScope)
	require.Empty(t, again.IssueUIDs)
	require.NoError(t, tx.Commit())
}

func TestScopedMoveDestinationPassAlwaysReconcilesLinks(t *testing.T) {
	ctx := t.Context()
	d, source, moved := incrementalTestStore(t)
	dest, err := d.CreateProject(ctx, "dest-links")
	require.NoError(t, err)
	for _, project := range []db.Project{source, dest} {
		_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}
	destPeer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-peer", Author: "tester"})
	require.NoError(t, err)

	destShort, err := shortid.Derive(moved.UID, shortid.MinLength)
	require.NoError(t, err)
	snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, moved.UID, destShort, moved.Title)
	moveEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.moved", moveEventPayload(t, moved, source, dest, destShort, snapJSON), 9_000_000_000_050)
	linkEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.linked", fmt.Sprintf(`{"from_uid":%q,"to_uid":%q,"type":"blocks"}`, moved.UID, destPeer.UID), 9_000_000_000_051)
	linkEv.RelatedIssueUID = &destPeer.UID
	linkEv = rehashRemoteEvent(t, linkEv)
	_, err = d.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
	require.NoError(t, err)
	_, err = d.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{linkEv})
	require.NoError(t, err)

	tx, err := d.BeginTx(withOwnershipFence(ctx), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	// Even when the caller starts with reconcileLinks=false, moving an issue
	// forces link reconciliation on the destination pass.
	require.NoError(t, d.materializeFederatedProjectScopedTx(ctx, tx, source.ID, federatedMaterializeOptions{
		issueScope:     []string{moved.UID},
		reconcileLinks: false,
	}))
	require.NoError(t, tx.Commit())

	links, err := d.LinksByIssue(ctx, moved.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "destination pass during scoped move must reconcile links even when caller passed reconcileLinks=false")
	require.Equal(t, destPeer.ID, links[0].ToIssueID)
}
