package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

type clockRecoveryStore interface {
	db.Storage
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func clockRecoveryProject(t *testing.T, store db.Storage, name string) db.Project {
	t.Helper()
	p, err := store.CreateProject(t.Context(), name)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
	require.NoError(t, err)
	return p
}

func clockRecoveryEvent(t *testing.T, store db.Storage, p db.Project, physical int64) db.Event {
	t.Helper()
	_, event, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	event.HLCPhysicalMS = physical
	event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
	require.NoError(t, err)
	_, err = store.(clockRecoveryStore).ExecContext(t.Context(), `UPDATE events SET hlc_physical_ms=$1,content_hash=$2 WHERE uid=$3`, physical, event.ContentHash, event.UID)
	require.NoError(t, err)
	return event
}

func clockRecoveryQuarantine(t *testing.T, store db.Storage, p db.Project, event db.Event) db.FederationQuarantine {
	t.Helper()
	q, err := store.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{ProjectID: p.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "future clock"})
	require.NoError(t, err)
	return q
}

func checkFederationClockRecovery(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p := clockRecoveryProject(t, store, "first-project")
	other := clockRecoveryProject(t, store, "second-project")
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, ordinary, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "ordinary", Author: "worker"})
	require.NoError(t, err)
	q := clockRecoveryQuarantine(t, store, p, ordinary)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "worker"})
	require.NoError(t, err)
	var count int
	require.NoError(t, store.(clockRecoveryStore).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=$1`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
	first := clockRecoveryEvent(t, store, p, future)
	q = clockRecoveryQuarantine(t, store, p, first)
	_, err = store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.(clockRecoveryStore).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=$1`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
	_, retryEvent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "after retry", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, future, retryEvent.HLCPhysicalMS)
	// The retry event is also ahead and belongs to this refused batch.
	q, err = store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: p.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: first.ID, LastEventID: retryEvent.ID, EventUIDs: []string{first.UID, retryEvent.UID}, Error: "future clock"})
	require.NoError(t, err)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "worker"})
	require.NoError(t, err)
	for _, project := range []db.Project{p, other} {
		issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after skip", Author: "worker"})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), event.HLCPhysicalMS, 60_000)
		claim, err := store.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), claim.Event.HLCPhysicalMS, 60_000)
	}
	retained, err := store.EventsByUIDs(ctx, p.ID, []string{first.UID})
	require.NoError(t, err)
	require.Equal(t, first.ID, retained[0].ID)
	require.Equal(t, first.UID, retained[0].UID)
	require.Equal(t, first.HLCPhysicalMS, retained[0].HLCPhysicalMS)
	require.Equal(t, first.ContentHash, retained[0].ContentHash)
	require.Equal(t, first.Payload, retained[0].Payload)
	second := clockRecoveryEvent(t, store, other, future+1)
	q = clockRecoveryQuarantine(t, store, other, second)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: other.ID, Actor: "worker"})
	require.NoError(t, err)
	_, later, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "after second skip", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), later.HLCPhysicalMS, 60_000)
	remote := db.RemoteEventFromStored(first)
	remote.EventUID, err = uid.New()
	require.NoError(t, err)
	remote.OriginInstanceUID, err = uid.New()
	require.NoError(t, err)
	remote.ContentHash, err = db.RemoteEventContentHash(remote)
	require.NoError(t, err)
	_, err = store.InsertRemoteEvent(ctx, p.ID, remote)
	require.NoError(t, err)
	_, later, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "after remote", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, future, later.HLCPhysicalMS)
	return nil
}

func checkFederationClockOtherProject(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p := clockRecoveryProject(t, store, "skipped-project")
	other := clockRecoveryProject(t, store, "other-project")
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	first := clockRecoveryEvent(t, store, p, future)
	otherEvent := clockRecoveryEvent(t, store, other, future+1)
	var err error
	otherEvent.OriginInstanceUID, err = uid.New()
	require.NoError(t, err)
	otherEvent.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(otherEvent))
	require.NoError(t, err)
	_, err = store.(clockRecoveryStore).ExecContext(ctx, `UPDATE events SET origin_instance_uid=$1,content_hash=$2 WHERE uid=$3`, otherEvent.OriginInstanceUID, otherEvent.ContentHash, otherEvent.UID)
	require.NoError(t, err)
	q := clockRecoveryQuarantine(t, store, p, first)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "worker"})
	require.NoError(t, err)
	_, later, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "later", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, otherEvent.HLCPhysicalMS, later.HLCPhysicalMS)
	return nil
}

func checkFederationFutureIngest(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, local, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "existing", Author: "worker"})
	require.NoError(t, err)
	remote := db.RemoteEventFromStored(local)
	remote.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	remote.ContentHash, err = db.RemoteEventContentHash(remote)
	require.NoError(t, err)
	_, err = store.(clockRecoveryStore).ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1,content_hash=$2 WHERE uid=$3`, remote.HLCPhysicalMS, remote.ContentHash, remote.EventUID)
	require.NoError(t, err)
	params := db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: remote.OriginInstanceUID, BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: remote}}}
	got, err := store.IngestFederationEvents(ctx, params)
	require.NoError(t, err)
	require.Equal(t, 1, got.Duplicates)
	conflict := remote
	conflict.HLCPhysicalMS++
	conflict.ContentHash, err = db.RemoteEventContentHash(conflict)
	require.NoError(t, err)
	params.Events[0].Event = conflict
	_, err = store.IngestFederationEvents(ctx, params)
	require.ErrorIs(t, err, db.ErrRemoteEventConflict)
	remote.EventUID, err = uid.New()
	require.NoError(t, err)
	remote.HLCPhysicalMS = time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	remote.ContentHash, err = db.RemoteEventContentHash(remote)
	require.NoError(t, err)
	params.Events[0].Event = remote
	_, err = store.IngestFederationEvents(ctx, params)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, remote.EventUID)
	require.ErrorContains(t, err, "2500-01-01")
	require.ErrorContains(t, err, fmt.Sprintf("%dd", (remote.HLCPhysicalMS-time.Now().UnixMilli())/int64(24*time.Hour/time.Millisecond)))
	return nil
}

// Local work created while a push is quarantined inherits the held event's
// clock. Skipping recovers later writes, while the queued work keeps its clock.
func checkFederationHeldClockWrites(t *testing.T, spoke db.Storage, backend Backend) error {
	ctx := t.Context()
	projects := []db.Project{clockRecoveryProject(t, spoke, "first-project"), clockRecoveryProject(t, spoke, "second-project")}
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	held := clockRecoveryEvent(t, spoke, projects[0], future)
	q := clockRecoveryQuarantine(t, spoke, projects[0], held)
	queued := make([]db.Event, 0, len(projects))
	for _, p := range projects {
		issue, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "queued while held", Author: "worker"})
		require.NoError(t, err)
		require.Equal(t, future, event.HLCPhysicalMS)
		queued = append(queued, event)
		claim, err := spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: p.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.Equal(t, future, claim.Event.HLCPhysicalMS)
	}
	_, err := spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: projects[0].ID, Actor: "worker"})
	require.NoError(t, err)
	retained, err := spoke.EventsByUIDs(ctx, projects[0].ID, []string{held.UID})
	require.NoError(t, err)
	require.Equal(t, held.ContentHash, retained[0].ContentHash)
	require.Equal(t, held.HLCPhysicalMS, retained[0].HLCPhysicalMS)
	hub := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	for i, p := range projects {
		issue, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "after skip", Author: "worker"})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), event.HLCPhysicalMS, 60_000)
		claim, err := spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: p.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), claim.Event.HLCPhysicalMS, 60_000)
		hubProject, err := hub.CreateProjectWithUID(ctx, p.Name, p.UID)
		require.NoError(t, err)
		_, err = hub.EnableProjectFederation(ctx, hubProject.ID, "worker")
		require.NoError(t, err)
		binding, err := spoke.FederationBindingByProject(ctx, p.ID)
		require.NoError(t, err)
		pending, err := spoke.PendingFederationPushEvents(ctx, p.ID, spoke.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Len(t, pending, 2)
		require.Equal(t, queued[i].UID, pending[0].UID)
		require.Equal(t, event.UID, pending[1].UID)
		params := db.FederationIngestParams{ProjectID: hubProject.ID, SpokeInstanceUID: spoke.InstanceUID(), BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: pending[0].ID, Event: db.RemoteEventFromStored(pending[0])}, {SourceEventID: pending[1].ID, Event: db.RemoteEventFromStored(pending[1])}}}
		_, err = hub.IngestFederationEvents(ctx, params)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		q := clockRecoveryQuarantine(t, spoke, p, queued[i])
		_, err = spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "worker"})
		require.NoError(t, err)
		binding, err = spoke.FederationBindingByProject(ctx, p.ID)
		require.NoError(t, err)
		pending, err = spoke.PendingFederationPushEvents(ctx, p.ID, spoke.InstanceUID(), binding.PushCursorEventID, 100)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		params.Events = []db.FederationIngestEvent{{SourceEventID: pending[0].ID, Event: db.RemoteEventFromStored(pending[0])}}
		result, err := hub.IngestFederationEvents(ctx, params)
		require.NoError(t, err)
		require.Equal(t, 1, result.Accepted)
	}
	return nil
}

func checkFederationClockRecoveryPreservesAcknowledgedLocalEvents(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	skippedProject := clockRecoveryProject(t, store, "skipped-project")
	cursorProject := clockRecoveryProject(t, store, "cursor-accepted-project")
	markerProject := clockRecoveryProject(t, store, "marker-accepted-project")
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	cursorAccepted := clockRecoveryEvent(t, store, cursorProject, future)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, cursorProject.ID, cursorAccepted.ID, nil))

	markerPending := clockRecoveryEvent(t, store, markerProject, future+1)
	markerAccepted := clockRecoveryEvent(t, store, markerProject, future+2)
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, markerProject.ID, []string{markerAccepted.UID}))
	binding, err := store.FederationBindingByProject(ctx, markerProject.ID)
	require.NoError(t, err)
	require.Less(t, binding.PushCursorEventID, markerAccepted.ID, "the earlier pending event keeps this acknowledgement out of order")
	acknowledged, err := store.IsFederationEventAcknowledged(ctx, markerProject.ID, markerAccepted.UID)
	require.NoError(t, err)
	require.True(t, acknowledged)

	held := clockRecoveryEvent(t, store, skippedProject, future+3)
	q := clockRecoveryQuarantine(t, store, skippedProject, held)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: skippedProject.ID, Actor: "worker"})
	require.NoError(t, err)

	latest, err := db.LatestEventHLC(ctx, store.(clockRecoveryStore))
	require.NoError(t, err)
	require.Equal(t, future+2, latest.PhysicalMS, "an acknowledged local event remains eligible after skip")
	for _, event := range []db.Event{cursorAccepted, markerPending, markerAccepted, held} {
		retained, err := store.EventsByUIDs(ctx, event.ProjectID, []string{event.UID})
		require.NoError(t, err)
		require.Len(t, retained, 1)
		require.Equal(t, event.ContentHash, retained[0].ContentHash)
	}
	return nil
}
