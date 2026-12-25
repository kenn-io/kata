package pgstore

import (
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/shortid"
	katauid "go.kenn.io/kata/internal/uid"
)

func openScopedPGStore(t *testing.T) *Store {
	t.Helper()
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
	return store
}

func pgRemoteEvent(t *testing.T, project db.Project, origin, issueUID, typ, actor, payload string, hlc int64) db.RemoteEvent {
	t.Helper()
	ev := db.RemoteEvent{
		EventUID:          mustUID(t),
		OriginInstanceUID: origin,
		ProjectUID:        project.UID,
		ProjectName:       project.Name,
		Type:              typ,
		Actor:             actor,
		Payload:           jsontext.Value(payload),
		HLCPhysicalMS:     hlc,
		CreatedAt:         time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	}
	if issueUID != "" {
		ev.IssueUID = &issueUID
	}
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
		CreatedAt:         formatStoredTime(ev.CreatedAt),
	})
	require.NoError(t, err)
	ev.ContentHash = hash
	return ev
}

func pgMovePayload(issue db.Issue, from, to db.Project, toShortID, snapshot string) string {
	return fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":%s}`,
		issue.UID, from.UID, issue.ShortID, to.UID, toShortID, snapshot)
}

func TestPGMaterializeFederatedEventsScopedMoveAndForeignEnvelopeLeavesSiblingsAlone(t *testing.T) {
	store := openScopedPGStore(t)
	ctx := t.Context()

	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	dest, err := store.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	for _, project := range []db.Project{source, dest} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}

	sourceSibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	batchSibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "batch-sibling", Author: "tester"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN ($1,$2)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	origin := mustUID(t)
	movedUID := mustUID(t)
	movedShort, err := shortid.Derive(movedUID, shortid.MinLength)
	require.NoError(t, err)
	createdPayload := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"born-in-source","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, movedUID, movedShort)
	createdEv := pgRemoteEvent(t, source, origin, movedUID, "issue.created", "tester", createdPayload, 9_000_000_000_001)
	moveEv := pgRemoteEvent(t, dest, origin, movedUID, "issue.moved", "tester",
		fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"from_short_id":%q,"to_project_uid":%q,"to_short_id":%q,"updated_at":"2026-05-23T12:00:00.000Z","snapshot":%s}`,
			movedUID, source.UID, movedShort, dest.UID, movedShort, createdPayload),
		9_000_000_000_002)
	updateEv := pgRemoteEvent(t, dest, origin, batchSibling.UID, "issue.updated", "tester",
		fmt.Sprintf(`{"issue_uid":%q,"title":"batch-updated"}`, batchSibling.UID), 9_000_000_000_003)

	_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{createdEv, moveEv, updateEv})
	require.NoError(t, err)

	pulledUIDs := []string{createdEv.EventUID, moveEv.EventUID, updateEv.EventUID}
	applyCtx, resets := feddb.WithFederationMoveResetCapture(ctx)
	applyCtx = feddb.WithFederationPulledEventUIDs(applyCtx, pulledUIDs)
	require.NoError(t, feddb.MaterializeFederatedEvents(applyCtx, store, dest.ID, pulledUIDs))

	gotMoved, err := store.IssueByUID(ctx, movedUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, dest.ID, gotMoved.ProjectID)
	require.Equal(t, "born-in-source", gotMoved.Title)

	gotBatch, err := store.IssueByUID(ctx, batchSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "batch-updated", gotBatch.Title)

	var resetProjects []int64
	for _, r := range resets.Resets {
		resetProjects = append(resetProjects, r.ProjectID)
	}
	require.Contains(t, resetProjects, source.ID)

	gotSourceSib, err := store.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title, "scoped pull move must not rebuild unrelated source issues")

	gotDestSib, err := store.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title, "scoped pull move must not rebuild unrelated destination issues")
}

func TestPGMaterializeFederatedEventsScopedSnapshotRelocationAndCronLeavesSiblingsAlone(t *testing.T) {
	store := openScopedPGStore(t)
	ctx := t.Context()

	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	dest, err := store.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	for _, project := range []db.Project{source, dest} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
	}

	held, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "held-local", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: held.ID, Author: "tester", Body: "spoke-local discussion"})
	require.NoError(t, err)
	sourceSibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN ($1,$2)`, sourceSibling.ID, destSibling.ID)
	require.NoError(t, err)

	origin := mustUID(t)
	snapEv := pgRemoteEvent(t, dest, origin, held.UID, "issue.snapshot", "tester",
		fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"relocated-via-snapshot","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, held.UID, held.ShortID),
		9_000_000_000_010)
	_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{snapEv})
	require.NoError(t, err)

	applyCtx, resets := feddb.WithFederationMoveResetCapture(ctx)
	applyCtx = feddb.WithFederationPulledEventUIDs(applyCtx, []string{snapEv.EventUID})
	require.NoError(t, feddb.MaterializeFederatedEvents(applyCtx, store, dest.ID, []string{snapEv.EventUID}))

	gotHeld, err := store.IssueByUID(ctx, held.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, held.ID, gotHeld.ID)
	require.Equal(t, dest.ID, gotHeld.ProjectID)
	require.Equal(t, "relocated-via-snapshot", gotHeld.Title)
	comments, err := store.CommentsByIssue(ctx, gotHeld.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "spoke-local discussion", comments[0].Body)
	require.NotEmpty(t, resets.Resets)

	gotSourceSib, err := store.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title)
	gotDestSib, err := store.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)

	// Cron-only pull must materialize cron jobs without rebuilding unrelated issues.
	jobUID := mustUID(t)
	jobEv := pgRemoteEvent(t, dest, origin, "", "cron.job.created", "tester",
		fmt.Sprintf(`{"uid":%q,"project_uid":%q,"name":"pulled-job","author":"tester","created_at":"2026-05-23T12:05:00Z","updated_at":"2026-05-23T12:05:00Z","definition":{"version":1,"kind":"job","enabled":false,"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"execute","prompt":"synthetic"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}}`, jobUID, dest.UID),
		9_000_000_000_020)
	_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{jobEv})
	require.NoError(t, err)
	require.NoError(t, feddb.MaterializeFederatedEvents(ctx, store, dest.ID, []string{jobEv.EventUID}))

	job, err := (db.CronSQL{Query: store}).Job(ctx, dest.ID, jobUID)
	require.NoError(t, err)
	require.Equal(t, "pulled-job", job.Name)
	gotDestSib, err = store.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)
}

func TestPGIngestAckAndRelayStayScoped(t *testing.T) {
	t.Run("ingest-move-and-edit-on-moved-issue", func(t *testing.T) {
		store := openScopedPGStore(t)
		ctx := t.Context()

		source, err := store.CreateProject(ctx, "source-project")
		require.NoError(t, err)
		dest, err := store.CreateProject(ctx, "dest-project")
		require.NoError(t, err)
		for _, project := range []db.Project{source, dest} {
			_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
			require.NoError(t, err)
		}

		moved, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "moving", Author: "tester"})
		require.NoError(t, err)
		sourceSib, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sib", Author: "tester"})
		require.NoError(t, err)
		destSib, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sib", Author: "tester"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id IN ($1,$2)`, sourceSib.ID, destSib.ID)
		require.NoError(t, err)

		origin := mustUID(t)
		destShort, err := shortid.Derive(moved.UID, shortid.MinLength)
		require.NoError(t, err)
		snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, moved.UID, destShort, moved.Title)
		moveEv := pgRemoteEvent(t, dest, origin, moved.UID, "issue.moved", "tester", pgMovePayload(moved, source, dest, destShort, snapJSON), 9_000_000_000_010)

		res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: dest.ID, SpokeInstanceUID: origin, EventFeatures: db.IssueMoveEventFeature,
			Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: moveEv}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Accepted)

		gotMoved, err := store.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, moved.ID, gotMoved.ID)
		require.Equal(t, dest.ID, gotMoved.ProjectID)

		gotSourceSib, err := store.IssueByUID(ctx, sourceSib.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotSourceSib.Title)
		gotDestSib, err := store.IssueByUID(ctx, destSib.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotDestSib.Title)

		editEv := pgRemoteEvent(t, dest, origin, moved.UID, "issue.updated", "tester",
			fmt.Sprintf(`{"issue_uid":%q,"title":"edited-after-move"}`, moved.UID), 9_000_000_000_020)
		res, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: dest.ID, SpokeInstanceUID: origin, EventFeatures: db.IssueMoveEventFeature,
			Events: []db.FederationIngestEvent{{SourceEventID: 2, Event: editEv}},
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.Accepted)

		gotMoved, err = store.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "edited-after-move", gotMoved.Title)
		gotDestSib, err = store.IssueByUID(ctx, destSib.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotDestSib.Title)
	})

	t.Run("acknowledge-push-superseded-snapshots", func(t *testing.T) {
		store := openScopedPGStore(t)
		ctx := t.Context()

		project, err := store.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		waitingIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "waiting-local", Author: "alice"})
		require.NoError(t, err)
		heldIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "held-local", Author: "alice"})
		require.NoError(t, err)
		untouchedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-original", Author: "alice"})
		require.NoError(t, err)

		adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
			ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "operator",
		})
		require.NoError(t, err)

		snapshots, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"issue.snapshot"}, Limit: 10})
		require.NoError(t, err)
		snapByIssue := map[string]db.Event{}
		for _, snap := range snapshots {
			require.NotNil(t, snap.IssueUID)
			snapByIssue[*snap.IssueUID] = snap
		}
		waitingSnap, heldSnap := snapByIssue[waitingIssue.UID], snapByIssue[heldIssue.UID]

		editedTitle := "waiting-edited"
		_, editEv, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: waitingIssue.ID, Title: &editedTitle, Actor: "alice"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=$1`, untouchedIssue.ID)
		require.NoError(t, err)

		payload := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(heldSnap.Payload), &payload))
		payload["title"] = "hub-copy"
		rawPayload, err := json.Marshal(payload)
		require.NoError(t, err)
		remote := pgRemoteEvent(t, project, mustUID(t), heldIssue.UID, "issue.snapshot", "operator", string(rawPayload), heldSnap.HLCPhysicalMS)
		_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{remote})
		require.NoError(t, err)

		err = store.AcknowledgeFederationPush(ctx, project.ID, editEv.ID, []string{waitingSnap.UID, heldSnap.UID})
		require.ErrorIs(t, err, feddb.ErrFederationPushAwaitsPull)
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, adopted.Binding.PushCursorEventID, binding.PushCursorEventID)

		for round := range 2 {
			publishCtx, published := feddb.WithFederationMoveResetCapture(ctx)
			require.NoError(t, store.AcknowledgeFederationPush(publishCtx, project.ID, editEv.ID, []string{heldSnap.UID, editEv.UID}))
			if round == 0 {
				require.Len(t, published.Resets, 1)
			} else {
				require.Empty(t, published.Resets)
			}
			gotHeld, err := store.IssueByUID(ctx, heldIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "hub-copy", gotHeld.Title)

			gotUntouched, err := store.IssueByUID(ctx, untouchedIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "untouched-local", gotUntouched.Title, "round %d must not rebuild unrelated issues", round)
		}
	})

	t.Run("accept-relay-deliveries", func(t *testing.T) {
		store := openScopedPGStore(t)
		ctx := t.Context()

		project, err := store.CreateProject(ctx, "relay-scoped-project")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
		})
		require.NoError(t, err)
		public, private, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
			ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public,
		}))
		//nolint:gosec // Synthetic test credential for an ephemeral testcontainer.
		parent, _, err := store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "pg-relay-parent-token", Actor: "relay-member", AdminActor: "admin"})
		require.NoError(t, err)
		peer := mustUID(t)
		//nolint:gosec // Synthetic test credential for an ephemeral testcontainer.
		grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
			ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: peer,
			ProtocolVersion: db.RelayProtocolVersion, Token: "pg-relay-leaf-token",
		})
		require.NoError(t, err)

		untouched, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-original", Author: "relay-member"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=$1`, untouched.ID)
		require.NoError(t, err)

		seal := func(event db.RemoteEvent, seq int64) db.RelayEnvelope {
			t.Helper()
			body, err := feddb.EncodeRelaySourceEvent(event)
			require.NoError(t, err)
			env, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
				Version: db.RelayProtocolVersion, BindingUID: grant.Enrollment.RelayBindingUID,
				ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), SenderInstanceUID: peer,
				ReceiverInstanceUID: store.InstanceUID(), Epoch: grant.Enrollment.RelayResetEpoch,
				Sequence: seq, Stream: db.RelayStreamEvent, Path: []string{peer},
				SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body,
			})
			require.NoError(t, err)
			return env
		}

		writeCtx := feddb.WithRootAttribution(ctx, db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}, "relay-member")
		relayedUID, err := katauid.New()
		require.NoError(t, err)
		relayedShort, err := shortid.Derive(relayedUID, shortid.MinLength)
		require.NoError(t, err)
		createdEv := pgRemoteEvent(t, project, peer, relayedUID, "issue.created", "relay-member",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"relayed-issue","body":"","author":"relay-member","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, relayedUID, relayedShort),
			9_000_000_000_500)
		accepted, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream:    db.RelayStreamEvent,
			Envelopes: []db.RelayEnvelope{seal(createdEv, 1)},
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), accepted.Through)
		gotRelayed, err := store.IssueByUID(ctx, relayedUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "relayed-issue", gotRelayed.Title)
		for _, ev := range accepted.InsertedEvents {
			require.NotNil(t, ev.IssueID)
			require.Equal(t, gotRelayed.ID, *ev.IssueID)
		}
		gotUntouched, err := store.IssueByUID(ctx, untouched.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title, "relay issue delivery must stay scoped")

		jobUID := mustUID(t)
		jobEv := pgRemoteEvent(t, project, peer, "", "cron.job.created", "relay-member",
			fmt.Sprintf(`{"uid":%q,"project_uid":%q,"name":"pg-relayed-job","author":"relay-member","created_at":"2026-05-23T12:02:00Z","updated_at":"2026-05-23T12:02:00Z","definition":{"version":1,"kind":"job","enabled":false,"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"execute","prompt":"synthetic"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}}`, jobUID, project.UID),
			9_000_000_000_600)
		cronAccepted, err := store.AcceptRelayDeliveries(writeCtx, grant.Enrollment.RelayBindingUID, db.RelayBatch{
			Stream:    db.RelayStreamEvent,
			After:     1,
			Envelopes: []db.RelayEnvelope{seal(jobEv, 2)},
		})
		require.NoError(t, err)
		require.Equal(t, int64(2), cronAccepted.Through)
		job, err := (db.CronSQL{Query: store}).Job(ctx, project.ID, jobUID)
		require.NoError(t, err)
		require.Equal(t, "pg-relayed-job", job.Name)
		gotUntouched, err = store.IssueByUID(ctx, untouched.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title, "relay cron delivery must stay scoped")
	})
}

func TestPGFederationFoldScopedMatchesFullQuery(t *testing.T) {
	store := openScopedPGStore(t)
	ctx := t.Context()

	dest, err := store.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	foreign, err := store.CreateProject(ctx, "foreign-project")
	require.NoError(t, err)

	plain, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "plain", Author: "tester"})
	require.NoError(t, err)

	movedUID := "01M00000000000000000000001"
	relocUID := "01R00000000000000000000001"
	roundTripUID := "01T00000000000000000000001"
	foreignOnlyUID := "01F00000000000000000000001"

	insert := func(uid string, pid int64, pname string, issueUID *string, typ, payload string, hlc int64) {
		t.Helper()
		_, err := store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 VALUES($1,$2,$3,$4,$5,$6,'tester',$7,$8,0,$9,'2026-05-23T12:00:00.000Z')`,
			uid, store.InstanceUID(), pid, pname, issueUID, typ, payload, hlc, strings.Repeat("e", 64))
		require.NoError(t, err)
	}

	insert("01E00000000000000000000001", dest.ID, dest.Name, nil, "project.author_rewritten", `{"from":"old","to":"new"}`, 50)
	insert("01E00000000000000000000002", source.ID, source.Name, &movedUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"moved"}`, movedUID), 100)
	insert("01E00000000000000000000003", dest.ID, dest.Name, &movedUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q}`, movedUID, source.UID, dest.UID), 200)

	// Snapshot relocation: source -> dest at HLC 300; stale source snapshot at HLC 400 (must stay excluded).
	insert("01E00000000000000000000004", source.ID, source.Name, &relocUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"orig"}`, relocUID), 150)
	insert("01E00000000000000000000005", dest.ID, dest.Name, &relocUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"relocated"}`, relocUID), 300)
	insert("01E00000000000000000000006", source.ID, source.Name, &relocUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000005"}`, 301)
	insert("01E00000000000000000000007", source.ID, source.Name, &relocUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"stale-source-snap"}`, relocUID), 400)

	// Round trip: source -> dest at HLC 500, dest -> source at HLC 600, later source snapshot at HLC 700 (must be included).
	insert("01E00000000000000000000008", source.ID, source.Name, &roundTripUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"rt-orig"}`, roundTripUID), 160)
	insert("01E00000000000000000000009", dest.ID, dest.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-dest"}`, roundTripUID), 500)
	insert("01E00000000000000000000010", source.ID, source.Name, &roundTripUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000009"}`, 501)
	insert("01E00000000000000000000011", source.ID, source.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-back"}`, roundTripUID), 600)
	insert("01E00000000000000000000012", dest.ID, dest.Name, &roundTripUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000011"}`, 601)
	insert("01E00000000000000000000013", source.ID, source.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-after-return"}`, roundTripUID), 700)

	insert("01E00000000000000000000014", foreign.ID, foreign.Name, &foreignOnlyUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"foreign"}`, foreignOnlyUID), 170)

	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	full, err := federationFoldEvents(ctx, tx, dest.ID)
	require.NoError(t, err)

	filterFull := func(scope []string) []db.FoldEvent {
		allowed := make(map[string]bool, len(scope))
		for _, uid := range scope {
			allowed[uid] = true
		}
		var want []db.FoldEvent
		for _, ev := range full {
			if strings.HasPrefix(ev.Type, "project.") || allowed[ev.IssueUID] {
				want = append(want, ev)
			}
		}
		return want
	}

	largeScope := make([]string, 600)
	for i := range largeScope {
		largeScope[i] = fmt.Sprintf("01Z%023d", i)
	}
	largeScope[0], largeScope[599] = plain.UID, relocUID

	for _, tc := range []struct {
		name  string
		scope []string
	}{
		{"plain", []string{plain.UID}},
		{"moved", []string{movedUID}},
		{"relocated-excludes-post-departure-snapshot", []string{relocUID}},
		{"roundtrip-includes-post-return-snapshot", []string{roundTripUID}},
		{"foreign-only-excluded", []string{foreignOnlyUID}},
		{"mixed", []string{plain.UID, movedUID, relocUID, roundTripUID, foreignOnlyUID}},
		{"over-500-uids", largeScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := federationFoldEventsForIssues(ctx, tx, dest.ID, tc.scope)
			require.NoError(t, err)
			require.Equal(t, filterFull(tc.scope), got)
		})
	}
}

func TestPGMaterializeFederatedEventsParkedMoveAndRepeatedAdoptionStayScoped(t *testing.T) {
	t.Run("parked-move-and-links", func(t *testing.T) {
		store := openScopedPGStore(t)
		ctx := t.Context()

		source, err := store.CreateProject(ctx, "source-project")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: source.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: source.ID, HubProjectUID: source.UID, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)

		parked, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "parked", Author: "tester"})
		require.NoError(t, err)
		linkedSib, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "linked-sib", Author: "tester"})
		require.NoError(t, err)
		untouchedSib, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "untouched-sib", Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: parked.ID, ToIssueID: linkedSib.ID, Type: "blocks", Author: "tester",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: parked.ID,
			FromShortID: parked.ShortID, FromUID: parked.UID,
			ToShortID: linkedSib.ShortID, ToUID: linkedSib.UID,
			Actor: "tester",
		})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=$1`, untouchedSib.ID)
		require.NoError(t, err)

		unjoinedDest := db.Project{UID: mustUID(t), Name: "unjoined-project"}
		snapJSON := fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z"}`, parked.UID, parked.ShortID, parked.Title)
		moveEv := pgRemoteEvent(t, unjoinedDest, mustUID(t), parked.UID, "issue.moved", "tester", pgMovePayload(parked, source, unjoinedDest, parked.ShortID, snapJSON), 9_000_000_000_020)

		_, err = store.InsertRemoteEvents(ctx, source.ID, []db.RemoteEvent{moveEv})
		require.NoError(t, err)
		applyCtx := feddb.WithFederationPulledEventUIDs(ctx, []string{moveEv.EventUID})
		require.NoError(t, store.MaterializeFederatedEvents(applyCtx, source.ID, []string{moveEv.EventUID}))

		placeholder, err := store.ProjectByUID(ctx, unjoinedDest.UID)
		require.NoError(t, err)
		require.NotNil(t, placeholder.DeletedAt)
		gotParked, err := store.IssueByUID(ctx, parked.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, placeholder.ID, gotParked.ProjectID)
		gotUntouched, err := store.IssueByUID(ctx, untouchedSib.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title)
	})

	t.Run("repeated-adoption-deltas-and-large-batch", func(t *testing.T) {
		store := openScopedPGStore(t)
		ctx := t.Context()

		project, err := store.CreateProject(ctx, "hub-project")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
		require.NoError(t, err)

		winnerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "winner-hub", Author: "tester"})
		require.NoError(t, err)
		loserIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "loser-hub", Author: "tester"})
		require.NoError(t, err)
		peerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "peer-hub", Author: "tester"})
		require.NoError(t, err)
		untouchedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched-hub", Author: "tester"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE id=$1`, untouchedIssue.ID)
		require.NoError(t, err)

		spokeUID := mustUID(t)
		enrollment, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: spokeUID, ProjectID: &project.ID, Actor: "tester",
			Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)

		newerAt := winnerIssue.UpdatedAt.Add(2 * time.Minute).UTC().Format(db.EventTimestampFormat)
		olderAt := loserIssue.UpdatedAt.Add(-2 * time.Minute).UTC().Format(db.EventTimestampFormat)
		winSnap := pgRemoteEvent(t, project, spokeUID, winnerIssue.UID, "issue.snapshot", "tester",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"winner-from-spoke","body":"new body","author":"tester","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":%q,"author":"tester","created_at":%q}],"created_at":"2026-05-23T11:00:00.000Z","updated_at":%q}`,
				winnerIssue.UID, winnerIssue.ShortID, peerIssue.UID, newerAt, newerAt),
			9_000_000_000_100)
		loseSnap := pgRemoteEvent(t, project, spokeUID, loserIssue.UID, "issue.snapshot", "tester",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"loser-from-spoke","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T11:00:00.000Z","updated_at":%q}`,
				loserIssue.UID, loserIssue.ShortID, olderAt),
			9_000_000_000_100)

		res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			EventFeatures:                    feddb.SupportedEventFeatures,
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

		gotWinner, err := store.IssueByUID(ctx, winnerIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "winner-from-spoke", gotWinner.Title)
		links, err := store.LinksByIssue(ctx, gotWinner.ID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		require.Equal(t, peerIssue.ID, links[0].ToIssueID)

		gotLoser, err := store.IssueByUID(ctx, loserIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "loser-hub", gotLoser.Title)
		gotUntouched, err := store.IssueByUID(ctx, untouchedIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title)

		// Also verify batches above 500 UIDs stay scoped on PostgreSQL.
		const count = 520
		origin := mustUID(t)
		largeBatch := make([]db.FederationIngestEvent, count)
		for i := range count {
			uid := mustUID(t)
			short, err := shortid.Derive(uid, shortid.MinLength)
			require.NoError(t, err)
			ev := pgRemoteEvent(t, project, origin, uid, "issue.created", "tester",
				fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"item-%d","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, uid, short, i),
				9_000_000_001_000+int64(i))
			largeBatch[i] = db.FederationIngestEvent{SourceEventID: int64(i + 1), Event: ev}
		}
		largeRes, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin, Events: largeBatch,
		})
		require.NoError(t, err)
		require.Equal(t, count, largeRes.Accepted)
		gotUntouched, err = store.IssueByUID(ctx, untouchedIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "untouched-local", gotUntouched.Title, "batches over 500 UIDs must stay scoped")
	})
}

func pgStoreDatabaseDeadlocks(ctx context.Context, t *testing.T, store *Store) int64 {
	t.Helper()
	_, err := store.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
	require.NoError(t, err)
	var deadlocks int64
	err = store.QueryRowContext(ctx,
		`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&deadlocks)
	require.NoError(t, err)
	return deadlocks
}

// Two competing snapshot relocations on separate project pairs both acquire
// FOR SHARE on project_access_revision first. Coordinating their initial
// shared-lock acquisition with transaction fences proves both roll back and
// restart with FOR UPDATE cleanly instead of deadlocking on an in-place
// FOR SHARE -> FOR UPDATE upgrade (which withSerializableTx would otherwise
// hide behind a retry while incrementing pg_stat_database.deadlocks).
func TestPGScopedMoveUpgradeLockConcurrencyDoesNotDeadlock(t *testing.T) {
	store := openScopedPGStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	type relocationPair struct {
		source db.Project
		dest   db.Project
		held   db.Issue
		snap   db.RemoteEvent
		title  string
	}
	origin := mustUID(t)
	setupPair := func(suffix string, hlc int64) relocationPair {
		source, err := store.CreateProject(ctx, "conc-source-"+suffix)
		require.NoError(t, err)
		dest, err := store.CreateProject(ctx, "conc-dest-"+suffix)
		require.NoError(t, err)
		hubURL := "https://hub-" + suffix + ".example"
		for _, project := range []db.Project{source, dest} {
			_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hubURL,
				HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
			})
			require.NoError(t, err)
		}
		held, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: source.ID, Title: "held-" + suffix, Author: "tester",
		})
		require.NoError(t, err)
		title := "relocated-concurrent-" + suffix
		snap := pgRemoteEvent(t, dest, origin, held.UID, "issue.snapshot", "tester",
			fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":%q,"body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`, held.UID, held.ShortID, title),
			hlc)
		_, err = store.InsertRemoteEvents(ctx, dest.ID, []db.RemoteEvent{snap})
		require.NoError(t, err)
		return relocationPair{source: source, dest: dest, held: held, snap: snap, title: title}
	}

	pairA := setupPair("a", 9_000_000_000_010)
	pairB := setupPair("b", 9_000_000_000_020)

	deadlocksBefore := pgStoreDatabaseDeadlocks(ctx, t, store)

	// Hold both relocations in their first transaction fence, immediately after
	// each has acquired FOR SHARE on project_access_revision, so both discover
	// their snapshot relocation while holding the shared lock simultaneously.
	var arrived atomic.Int32
	bothShared := make(chan struct{})
	var closeOnce sync.Once
	barrierFence := func(calls *atomic.Int32) db.TransactionFence {
		return func(fenceCtx context.Context, _ db.Transaction) error {
			if calls.Add(1) == 1 {
				if arrived.Add(1) == 2 {
					closeOnce.Do(func() { close(bothShared) })
				}
				select {
				case <-bothShared:
				case <-fenceCtx.Done():
					return fenceCtx.Err()
				}
			}
			return nil
		}
	}

	var callsA, callsB atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	runRelocation := func(pair relocationPair, calls *atomic.Int32) {
		wg.Go(func() {
			applyCtx := feddb.WithFederationPulledEventUIDs(ctx, []string{pair.snap.EventUID})
			applyCtx = db.WithTransactionFence(applyCtx, barrierFence(calls))
			errs <- store.MaterializeFederatedEvents(applyCtx, pair.dest.ID, []string{pair.snap.EventUID})
		})
	}
	runRelocation(pairA, &callsA)
	runRelocation(pairB, &callsB)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, deadlocksBefore, pgStoreDatabaseDeadlocks(ctx, t, store),
		"competing snapshot relocations must record zero PostgreSQL deadlocks")
	require.GreaterOrEqual(t, callsA.Load(), int32(2), "first relocation must coordinate on FOR SHARE and restart with FOR UPDATE")
	require.GreaterOrEqual(t, callsB.Load(), int32(2), "second relocation must coordinate on FOR SHARE and restart with FOR UPDATE")

	for _, pair := range []relocationPair{pairA, pairB} {
		gotHeld, err := store.IssueByUID(ctx, pair.held.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
		require.Equal(t, pair.held.ID, gotHeld.ID)
		require.Equal(t, pair.dest.ID, gotHeld.ProjectID)
		require.Equal(t, pair.title, gotHeld.Title)
	}
}

func TestPGMaterializeFederatedEventsRematchConsistentAcrossPulledSubsets(t *testing.T) {
	ctx := t.Context()
	store := openScopedPGStore(t)
	project, err := store.CreateProject(ctx, "pg-rematch-source")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "tester",
	})
	require.NoError(t, err)
	existing, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "existing", Author: "tester"})
	require.NoError(t, err)

	var echoEventID int64
	var echoEventUID string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT id, uid FROM events WHERE issue_id = $1 ORDER BY id ASC LIMIT 1`, existing.ID).Scan(&echoEventID, &echoEventUID))

	origin := mustUID(t)
	updateEv := pgRemoteEvent(t, project, origin, existing.UID, "issue.updated", "tester", `{"title":"updated-rematch"}`, 9_000_000_000_030)
	_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{updateEv})
	require.NoError(t, err)
	var pulledID int64
	require.NoError(t, store.QueryRowContext(ctx, `SELECT id FROM events WHERE uid = $1`, updateEv.EventUID).Scan(&pulledID))
	require.Less(t, echoEventID, pulledID)

	applyCtx := feddb.WithFederationPulledEventUIDs(ctx, []string{updateEv.EventUID})
	require.NoError(t, store.MaterializeFederatedEvents(applyCtx, project.ID, []string{echoEventUID, updateEv.EventUID}))

	from, through, _, ok, err := store.MCPEventsRematch(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	require.LessOrEqual(t, from, echoEventID)
	require.GreaterOrEqual(t, through, pulledID)
}

func TestPGAcknowledgeSupersededFederationSnapshotsReturnsAffectedIssueUIDs(t *testing.T) {
	ctx := t.Context()
	store := openScopedPGStore(t)
	project, err := store.CreateProject(ctx, "pg-superseded-ack")
	require.NoError(t, err)
	first, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: "tester"})
	require.NoError(t, err)
	second, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "second", Author: "tester"})
	require.NoError(t, err)

	snap1 := pgRemoteEvent(t, project, store.InstanceUID(), first.UID, "issue.snapshot", "tester",
		fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"first-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}`, first.UID, first.ShortID),
		9_000_000_000_040)
	snap2 := pgRemoteEvent(t, project, store.InstanceUID(), second.UID, "issue.snapshot", "tester",
		fmt.Sprintf(`{"uid":%q,"short_id":%q,"title":"second-snap","body":"","author":"tester","status":"open","metadata":{},"created_at":"2026-05-23T10:00:00.000Z"}`, second.UID, second.ShortID),
		9_000_000_000_041)
	_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{snap1, snap2})
	require.NoError(t, err)

	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	res, err := feddb.AcknowledgeSupersededFederationSnapshots(ctx, tx, project.ID, store.InstanceUID(), []string{snap1.EventUID, snap2.EventUID, "missing-event-uid"})
	require.NoError(t, err)
	require.Equal(t, int64(2), res.Deleted)
	require.False(t, res.FullScope)
	require.ElementsMatch(t, []string{first.UID, second.UID}, res.IssueUIDs)

	again, err := feddb.AcknowledgeSupersededFederationSnapshots(ctx, tx, project.ID, store.InstanceUID(), []string{snap1.EventUID, snap2.EventUID})
	require.NoError(t, err)
	require.Zero(t, again.Deleted)
	require.False(t, again.FullScope)
	require.Empty(t, again.IssueUIDs)
	require.NoError(t, tx.Commit())
}

func TestLinkHistoryPayload(t *testing.T) {
	d := openScopedPGStore(t)
	dbtest.CheckLinkHistoryPayload(t, d, func(id int64) (string, []any) {
		return federationFoldEventsForProjectsQuery([]int64{id}, nil, true)
	})
}
