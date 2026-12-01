package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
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

func checkFederationFutureIngest(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	validIssue, err := uid.New()
	require.NoError(t, err)
	futureIssue, err := uid.New()
	require.NoError(t, err)
	valid := newRemoteEvent(t, project, &validIssue, "issue.created", "worker", origin, time.Now().UnixMilli(), IssueDocument(t, validIssue, jsontext.Value(`{}`)))
	remote := newRemoteEvent(t, project, &futureIssue, "issue.created", "worker", origin, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), IssueDocument(t, futureIssue, jsontext.Value(`{}`)))
	params := db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: origin, BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: valid}, {SourceEventID: 2, Event: remote}}}
	_, err = store.IngestFederationEvents(ctx, params)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, remote.EventUID)
	require.ErrorContains(t, err, "2100-01-01T00:00:00Z")
	_, err = store.IssueByUID(ctx, validIssue, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, afterRefusal, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after refusal", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), afterRefusal.HLCPhysicalMS, 60_000)
	_, err = store.InsertRemoteEvent(ctx, project.ID, remote)
	require.NoError(t, err)
	params.Events = params.Events[1:]
	got, err := store.IngestFederationEvents(ctx, params)
	require.NoError(t, err)
	require.Equal(t, 1, got.Duplicates)
	return nil
}

// Local work created while a push is quarantined inherits the held event's
// clock. Skipping recovers later writes.
func checkFederationHeldClockWrites(t *testing.T, spoke db.Storage) error {
	ctx := t.Context()
	ordinaryProject := clockRecoveryProject(t, spoke, "ordinary-project")
	_, ordinary, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: ordinaryProject.ID, Title: "ordinary", Author: "worker"})
	require.NoError(t, err)
	ordinaryQ := clockRecoveryQuarantine(t, spoke, ordinaryProject, ordinary)
	_, err = spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: ordinaryQ.ID, ProjectID: ordinaryProject.ID, Actor: "worker"})
	require.NoError(t, err)
	var count int
	require.NoError(t, spoke.(clockRecoveryStore).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=$1`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
	projects := []db.Project{clockRecoveryProject(t, spoke, "first-project"), clockRecoveryProject(t, spoke, "second-project")}
	now := time.Now().UTC()
	future := now.Add(11 * time.Minute).UnixMilli()
	held := clockRecoveryEvent(t, spoke, projects[0], future)
	q := clockRecoveryQuarantine(t, spoke, projects[0], held)
	for _, p := range projects {
		issue, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "queued while held", Author: "worker"})
		require.NoError(t, err)
		require.Equal(t, future, event.HLCPhysicalMS)
		claim, err := spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: p.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.Equal(t, future, claim.Event.HLCPhysicalMS)
	}
	_, err = spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: projects[0].ID, Actor: "worker", Now: now.Add(2 * time.Minute)})
	require.NoError(t, err)
	retained, err := spoke.EventsByUIDs(ctx, projects[0].ID, []string{held.UID})
	require.NoError(t, err)
	require.Equal(t, held.ID, retained[0].ID)
	require.Equal(t, held.UID, retained[0].UID)
	require.Equal(t, held.Payload, retained[0].Payload)
	require.Equal(t, held.ContentHash, retained[0].ContentHash)
	require.Equal(t, held.HLCPhysicalMS, retained[0].HLCPhysicalMS)
	for _, p := range projects {
		issue, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "after skip", Author: "worker"})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), event.HLCPhysicalMS, 60_000)
		claim, err := spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: p.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), claim.Event.HLCPhysicalMS, 60_000)
	}
	records, err := CollectImportRecords(ctx, spoke, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	require.NoError(t, spoke.ImportReplay(ctx, records, db.ImportOptions{}))
	_, next, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "after restore", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), next.HLCPhysicalMS, 60_000)
	var withoutKey []db.ImportRecord
	for _, record := range records {
		if meta, ok := record.(*db.MetaKV); ok && meta.Key == db.FederationClockRecoveryKey {
			continue
		}
		withoutKey = append(withoutKey, record)
	}
	require.NoError(t, spoke.ImportReplay(ctx, withoutKey, db.ImportOptions{}))
	require.NoError(t, spoke.(clockRecoveryStore).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=$1`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
	return nil
}

func checkFederationClockRecoveryPreservesAcknowledgedLocalEvents(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for i, kind := range []string{"cursor", "marker", "remote"} {
		t.Run(kind, func(t *testing.T) {
			skipped := clockRecoveryProject(t, store, kind+"-skipped")
			accepted := clockRecoveryProject(t, store, kind+"-accepted")
			clock := future + int64(i*10)
			if kind == "marker" {
				clockRecoveryEvent(t, store, accepted, clock-1)
			}
			if kind == "remote" {
				issueUID, err := uid.New()
				require.NoError(t, err)
				origin, err := uid.New()
				require.NoError(t, err)
				event := newRemoteEvent(t, accepted, &issueUID, "issue.created", "worker", origin, clock, IssueDocument(t, issueUID, jsontext.Value(`{}`)))
				_, err = store.InsertRemoteEvent(ctx, accepted.ID, event)
				require.NoError(t, err)
			} else {
				event := clockRecoveryEvent(t, store, accepted, clock)
				if kind == "cursor" {
					require.NoError(t, store.AcknowledgeFederationPush(ctx, accepted.ID, event.ID, nil))
				} else {
					require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, accepted.ID, []string{event.UID}))
					binding, err := store.FederationBindingByProject(ctx, accepted.ID)
					require.NoError(t, err)
					require.Less(t, binding.PushCursorEventID, event.ID)
				}
			}
			held := clockRecoveryEvent(t, store, skipped, clock+1)
			q := clockRecoveryQuarantine(t, store, skipped, held)
			_, err := store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: skipped.ID, Actor: "worker"})
			require.NoError(t, err)
			latest, err := db.LatestEventHLC(ctx, store.(clockRecoveryStore))
			require.NoError(t, err)
			require.Equal(t, clock, latest.PhysicalMS)
		})
	}
	return nil
}
