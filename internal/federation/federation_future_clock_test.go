package federation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/uid"
)

type clockTestStore interface {
	db.Storage
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type futureClockFixture struct {
	hub            db.Storage
	spoke          clockTestStore
	project, local db.Project
	binding        db.FederationBinding
	credential     config.FederationCredential
	credentials    moveCredentialStore
}

func newFutureClockFixture(t *testing.T, backend string, spokeBackend ...string) futureClockFixture {
	t.Helper()
	ctx := t.Context()
	var hub db.Storage
	var err error
	if backend == "postgres" {
		dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		hub, err = pgstore.Open(ctx, dsn)
	} else {
		hub, err = sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = hub.Close() })
	server := httptest.NewServer(daemon.NewServer(daemon.ServerConfig{DB: hub, Broadcaster: daemon.NewEventBroadcaster()}).Handler())
	t.Cleanup(server.Close)
	project, err := hub.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	var spoke clockTestStore
	if len(spokeBackend) > 0 && spokeBackend[0] == "postgres" {
		dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		spoke, err = pgstore.Open(ctx, dsn)
	} else {
		spoke, err = sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke.db"))
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = spoke.Close() })
	local, err := spoke.CreateProjectWithUID(ctx, project.Name, project.UID)
	require.NoError(t, err)
	binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: server.URL, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
	require.NoError(t, err)
	grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.InstanceUID(), ProjectID: &project.ID, Capabilities: "push,pull", Actor: "worker"})
	require.NoError(t, err)
	credential := config.FederationCredential{HubURL: server.URL, HubProjectID: project.ID, Token: grant.Token, Actor: "worker"}
	credentials := newMoveCredentialStore()
	credentials[project.UID] = credential
	return futureClockFixture{hub, spoke, project, local, binding, credential, credentials}
}

func TestDirectPushFutureClockQuarantinesBatch(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			fixture := newFutureClockFixture(t, backend)
			hub, spoke, project, local := fixture.hub, fixture.spoke, fixture.project, fixture.local
			binding, credential, credentials := fixture.binding, fixture.credential, fixture.credentials
			valid, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "valid", Author: "worker"})
			require.NoError(t, err)
			future, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "future", Author: "worker"})
			require.NoError(t, err)
			event.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
			hash, err := db.RemoteEventContentHash(db.RemoteEventFromStored(event))
			require.NoError(t, err)
			_, err = spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms = ?, content_hash = ? WHERE uid = ?`, event.HLCPhysicalMS, hash, event.UID)
			require.NoError(t, err)
			err = SyncFederationOnce(ctx, spoke, binding, credential, credentials)
			require.ErrorContains(t, err, event.UID)
			quarantine, err := spoke.ActiveFederationQuarantine(ctx, local.ID, db.FederationQuarantineDirectionPush)
			require.NoError(t, err)
			require.Contains(t, quarantine.Error, event.UID)
			require.Contains(t, quarantine.Error, "2100-01-01")
			require.Contains(t, quarantine.Error, "ahead")
			spokeServer := httptest.NewServer(daemon.NewServer(daemon.ServerConfig{DB: spoke, Broadcaster: daemon.NewEventBroadcaster()}).Handler())
			t.Cleanup(spokeServer.Close)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, spokeServer.URL+"/api/v1/federation/status", nil)
			require.NoError(t, err)
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			require.Equal(t, http.StatusOK, response.StatusCode)
			var status api.FederationStatusBody
			require.NoError(t, json.UnmarshalRead(response.Body, &status))
			require.Len(t, status.Statuses, 1)
			require.Len(t, status.Statuses[0].ActiveQuarantines, 1)
			require.Contains(t, status.Statuses[0].ActiveQuarantines[0].Error, event.UID)
			require.Contains(t, status.Statuses[0].ActiveQuarantines[0].Error, "2100-01-01")
			_, err = hub.IssueByUID(ctx, valid.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			_, err = hub.IssueByUID(ctx, future.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			before := time.Now()
			_, hubEvent, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "hub edit", Author: "worker"})
			require.NoError(t, err)
			require.InDelta(t, before.UnixMilli(), hubEvent.HLCPhysicalMS, 1000)
		})
	}
}

// A hub may already hold a future event accepted by an older version. If its
// reply was lost, the spoke must be able to resend the same event.
func TestDirectPushFutureClockResendsAcceptedEvent(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			f := newFutureClockFixture(t, backend)
			_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "retry", Author: "worker"})
			require.NoError(t, err)
			client, err := NewClient(ctx, f.credential.HubURL, f.credential.Token, clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			// Seed a previously accepted event, then model the clock value an
			// older hub could have stored before the clock limit existed.
			_, err = f.hub.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: f.project.ID, SpokeInstanceUID: f.spoke.InstanceUID(), BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: event.ID, Event: db.RemoteEventFromStored(event)}}})
			require.NoError(t, err)
			event.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
			event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
			require.NoError(t, err)
			executor := f.hub.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			_, err = executor.ExecContext(ctx, `UPDATE events SET hlc_physical_ms = $1, content_hash = $2 WHERE uid = $3`, event.HLCPhysicalMS, event.ContentHash, event.UID)
			require.NoError(t, err)
			_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms = ?, content_hash = ? WHERE uid = ?`, event.HLCPhysicalMS, event.ContentHash, event.UID)
			require.NoError(t, err)
			require.NoError(t, SyncFederationOnce(ctx, f.spoke, f.binding, f.credential, f.credentials))
			binding, err := f.spoke.FederationBindingByProject(ctx, f.local.ID)
			require.NoError(t, err)
			require.Equal(t, event.ID, binding.PushCursorEventID)
			_, err = f.spoke.ActiveFederationQuarantine(ctx, f.local.ID, db.FederationQuarantineDirectionPush)
			require.ErrorIs(t, err, db.ErrNotFound)
			// Same UID with different content remains a conflict.
			event.HLCPhysicalMS++
			event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
			require.NoError(t, err)
			_, err = client.IngestProjectEvents(ctx, f.project.ID, []api.FederationIngestEventEnvelope{federationIngestEnvelope(event)})
			var status *HubStatusError
			require.ErrorAs(t, err, &status)
			require.Equal(t, http.StatusConflict, status.StatusCode)
		})
	}
}

func TestFutureClockSkipRestoresLocalWrites(t *testing.T) {
	for _, hubBackend := range []string{"sqlite", "postgres"} {
		for _, spokeBackend := range []string{"sqlite", "postgres"} {
			t.Run(hubBackend+"/"+spokeBackend, func(t *testing.T) {
				f := newFutureClockFixture(t, hubBackend, spokeBackend)
				ctx := t.Context()
				_, old, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
				require.NoError(t, err)
				old.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
				old.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(old))
				require.NoError(t, err)
				_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1, content_hash=$2 WHERE uid=$3`, old.HLCPhysicalMS, old.ContentHash, old.UID)
				require.NoError(t, err)
				require.ErrorContains(t, SyncFederationOnce(ctx, f.spoke, f.binding, f.credential, f.credentials), old.UID)
				quarantine, err := f.spoke.ActiveFederationQuarantine(ctx, f.local.ID, db.FederationQuarantineDirectionPush)
				require.NoError(t, err)
				_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: f.local.ID, Actor: "worker", Reason: "clock corrected"})
				require.NoError(t, err)
				_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "later", Author: "worker"})
				require.NoError(t, err)
				require.InDelta(t, time.Now().UnixMilli(), event.HLCPhysicalMS, 60_000)
				binding, err := f.spoke.FederationBindingByProject(ctx, f.local.ID)
				require.NoError(t, err)
				require.NoError(t, SyncFederationOnce(ctx, f.spoke, binding, f.credential, f.credentials))
				_, err = f.hub.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
				claim, err := f.spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: f.local.ID, IssueRef: *event.IssueUID, Principal: db.ClaimPrincipal{HolderInstanceUID: f.spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
				require.NoError(t, err)
				require.InDelta(t, time.Now().UnixMilli(), claim.Event.HLCPhysicalMS, 60_000)
				binding, err = f.spoke.FederationBindingByProject(ctx, f.local.ID)
				require.NoError(t, err)
				require.NoError(t, SyncFederationOnce(ctx, f.spoke, binding, f.credential, f.credentials))
				stored, err := f.spoke.EventsByUIDs(ctx, f.local.ID, []string{old.UID})
				require.NoError(t, err)
				require.Len(t, stored, 1)
				require.Equal(t, old.ID, stored[0].ID)
				require.Equal(t, old.UID, stored[0].UID)
				require.Equal(t, old.HLCPhysicalMS, stored[0].HLCPhysicalMS)
				require.Equal(t, old.ContentHash, stored[0].ContentHash)
				require.Equal(t, old.Payload, stored[0].Payload)
				hubOther, err := f.hub.CreateProject(ctx, "other-project")
				require.NoError(t, err)
				_, err = f.hub.EnableProjectFederation(ctx, hubOther.ID, "worker")
				require.NoError(t, err)
				other, err := f.spoke.CreateProjectWithUID(ctx, hubOther.Name, hubOther.UID)
				require.NoError(t, err)
				_, otherEvent, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "other", Author: "worker"})
				require.NoError(t, err)
				require.InDelta(t, time.Now().UnixMilli(), otherEvent.HLCPhysicalMS, 60_000)
				otherClaim, err := f.spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: other.ID, IssueRef: *otherEvent.IssueUID, Principal: db.ClaimPrincipal{HolderInstanceUID: f.spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
				require.NoError(t, err)
				require.InDelta(t, time.Now().UnixMilli(), otherClaim.Event.HLCPhysicalMS, 60_000)
				otherBinding, err := f.spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: other.ID, Role: db.FederationRoleSpoke, HubURL: f.credential.HubURL, HubProjectID: hubOther.ID, HubProjectUID: hubOther.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
				require.NoError(t, err)
				grant, err := f.hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: f.spoke.InstanceUID(), ProjectID: &hubOther.ID, Capabilities: "push,pull", Actor: "worker"})
				require.NoError(t, err)
				otherCredential := config.FederationCredential{HubURL: f.credential.HubURL, HubProjectID: hubOther.ID, Token: grant.Token, Actor: "worker"}
				f.credentials[hubOther.UID] = otherCredential
				require.NoError(t, SyncFederationOnce(ctx, f.spoke, otherBinding, otherCredential, f.credentials))
				_, err = f.hub.IssueByUID(ctx, *otherEvent.IssueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
			})
		}
	}
}

func TestFutureClockRetryKeepsClock(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx := t.Context()
	_, old, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=? WHERE uid=?`, future, old.UID)
	require.NoError(t, err)
	q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: old.ID, LastEventID: old.ID, EventUIDs: []string{old.UID}, Error: "future clock"})
	require.NoError(t, err)
	_, err = f.spoke.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
	require.NoError(t, err)
	_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "later", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, future, event.HLCPhysicalMS)
	var count int
	require.NoError(t, f.spoke.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=?`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
}

func TestFutureClockSkipRollback(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			f := newFutureClockFixture(t, "sqlite", backend)
			ctx := t.Context()
			_, old, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
			require.NoError(t, err)
			_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1 WHERE uid=$2`, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), old.UID)
			require.NoError(t, err)
			q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: old.ID, LastEventID: old.ID, EventUIDs: []string{old.UID}, Error: "future clock"})
			require.NoError(t, err)
			if backend == "postgres" {
				_, err = f.spoke.ExecContext(ctx, `CREATE FUNCTION fail_clock_skip() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'skip failed'; END $$`)
				require.NoError(t, err)
				_, err = f.spoke.ExecContext(ctx, `CREATE TRIGGER fail_skip BEFORE UPDATE ON federation_quarantine FOR EACH ROW EXECUTE FUNCTION fail_clock_skip()`)
			} else {
				_, err = f.spoke.ExecContext(ctx, `CREATE TRIGGER fail_skip BEFORE UPDATE ON federation_quarantine BEGIN SELECT RAISE(ABORT, 'skip failed'); END`)
			}
			require.NoError(t, err)
			_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
			require.Error(t, err)
			binding, err := f.spoke.FederationBindingByProject(ctx, f.local.ID)
			require.NoError(t, err)
			require.Equal(t, f.binding.PushCursorEventID, binding.PushCursorEventID)
			_, err = f.spoke.ActiveFederationQuarantine(ctx, f.local.ID, db.FederationQuarantineDirectionPush)
			require.NoError(t, err)
			var count int
			require.NoError(t, f.spoke.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			}).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=$1`, db.FederationClockRecoveryKey).Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestFutureClockRecoveryPreservesRemoteClock(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx := t.Context()
	_, old, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	old.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=? WHERE uid=?`, old.HLCPhysicalMS, old.UID)
	require.NoError(t, err)
	q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: old.ID, LastEventID: old.ID, EventUIDs: []string{old.UID}, Error: "future clock"})
	require.NoError(t, err)
	_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
	require.NoError(t, err)
	remote := db.RemoteEventFromStored(old)
	remote.EventUID, err = uid.New()
	require.NoError(t, err)
	remote.OriginInstanceUID, err = uid.New()
	require.NoError(t, err)
	remote.ContentHash, err = db.RemoteEventContentHash(remote)
	require.NoError(t, err)
	_, err = f.spoke.InsertRemoteEvents(ctx, f.local.ID, []db.RemoteEvent{remote})
	require.NoError(t, err)
	_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "after remote", Author: "worker"})
	require.NoError(t, err)
	require.Equal(t, remote.HLCPhysicalMS, event.HLCPhysicalMS)
}

func TestFutureClockSkipWithoutSkewLeavesNoBoundary(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx := t.Context()
	_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "ordinary", Author: "worker"})
	require.NoError(t, err)
	q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "refused"})
	require.NoError(t, err)
	_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
	require.NoError(t, err)
	var count int
	require.NoError(t, f.spoke.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}).QueryRowContext(ctx, `SELECT count(*) FROM meta WHERE key=?`, db.FederationClockRecoveryKey).Scan(&count))
	require.Zero(t, count)
}

func TestFutureClockRecoverySurvivesReopen(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx := t.Context()
	_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=? WHERE uid=?`, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), event.UID)
	require.NoError(t, err)
	q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "future clock"})
	require.NoError(t, err)
	_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
	require.NoError(t, err)
	var seq int
	var name, path string
	require.NoError(t, f.spoke.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}).QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &path))
	require.NoError(t, f.spoke.Close())
	reopened, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	_, later, err := reopened.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "after reopen", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), later.HLCPhysicalMS, 60_000)
}

func TestFutureClockRecoveryWithManySkippedEvents(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=? WHERE uid=?`, future, event.UID)
	require.NoError(t, err)
	_, err = f.spoke.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<5000)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
SELECT printf('%026d',seq.n),e.origin_instance_uid,e.project_id,e.project_name,e.issue_id,e.issue_uid,e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.content_hash,e.created_at FROM events e CROSS JOIN seq WHERE e.uid=?`, event.UID)
	require.NoError(t, err)
	q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "future clock"})
	require.NoError(t, err)
	_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
	require.NoError(t, err)
	_, later, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "after skip", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), later.HLCPhysicalMS, 60_000)
}

func TestFutureClockRecoveryRejectsInvalidStoredBoundary(t *testing.T) {
	f := newFutureClockFixture(t, "sqlite")
	ctx := t.Context()
	_, err := f.spoke.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?)`, db.FederationClockRecoveryKey, `{"event_id":0,"ceiling_ms":1}`)
	require.NoError(t, err)
	_, _, err = f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "new", Author: "worker"})
	require.ErrorContains(t, err, "invalid federation clock recovery")
}

func TestFutureClockSuccessiveSkipsKeepEarlierExclusion(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			f := newFutureClockFixture(t, "sqlite", backend)
			ctx := t.Context()
			base := time.Now()
			other, err := f.spoke.CreateProject(ctx, "second-project")
			require.NoError(t, err)
			_, err = f.spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: other.ID, Role: db.FederationRoleSpoke, HubURL: f.credential.HubURL, HubProjectID: f.project.ID, HubProjectUID: other.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
			require.NoError(t, err)
			skip := func(project db.Project, ahead time.Duration, at time.Time) db.Event {
				_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "future", Author: "worker"})
				require.NoError(t, err)
				event.HLCPhysicalMS = base.Add(ahead).UnixMilli()
				_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1 WHERE uid=$2`, event.HLCPhysicalMS, event.UID)
				require.NoError(t, err)
				q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "future clock"})
				require.NoError(t, err)
				_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: project.ID, Actor: "worker", Now: at})
				require.NoError(t, err)
				return event
			}
			first := skip(f.local, 12*time.Minute, base)
			skip(other, 30*time.Minute, base.Add(5*time.Minute))
			_, later, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "later", Author: "worker"})
			require.NoError(t, err)
			require.InDelta(t, base.UnixMilli(), later.HLCPhysicalMS, 60_000)
			stored, err := f.spoke.EventsByUIDs(ctx, f.local.ID, []string{first.UID})
			require.NoError(t, err)
			require.Equal(t, first.HLCPhysicalMS, stored[0].HLCPhysicalMS)
		})
	}
}

func TestFutureClockRecoveryNewInstanceRestore(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			f := newFutureClockFixture(t, "sqlite", backend)
			_, event, err := f.spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "future", Author: "worker"})
			require.NoError(t, err)
			event.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
			event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
			require.NoError(t, err)
			_, err = f.spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1,content_hash=$2 WHERE uid=$3`, event.HLCPhysicalMS, event.ContentHash, event.UID)
			require.NoError(t, err)
			q, err := f.spoke.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "future clock"})
			require.NoError(t, err)
			_, err = f.spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: f.local.ID, Actor: "worker"})
			require.NoError(t, err)
			var backup bytes.Buffer
			require.NoError(t, jsonl.Export(ctx, f.spoke, &backup, jsonl.ExportOptions{IncludeDeleted: true}))
			var target db.Storage
			if backend == "postgres" {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				target, err = pgstore.Open(ctx, dsn)
			} else {
				target, err = sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "restore.db"))
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = target.Close() })
			targetUID := target.InstanceUID()
			require.NotEqual(t, f.spoke.InstanceUID(), targetUID)
			require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(backup.Bytes()), target, jsonl.ImportOptions{NewInstance: true}))
			require.Equal(t, targetUID, target.InstanceUID())
			retained, err := target.EventsByUIDs(ctx, f.local.ID, []string{event.UID})
			require.NoError(t, err)
			require.Equal(t, event.ID, retained[0].ID)
			require.Equal(t, event.OriginInstanceUID, retained[0].OriginInstanceUID)
			_, later, err := target.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "restored", Author: "worker"})
			require.NoError(t, err)
			require.InDelta(t, time.Now().UnixMilli(), later.HLCPhysicalMS, 60_000)
			_, err = target.(clockTestStore).ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1 WHERE uid=$2`, event.HLCPhysicalMS+1, later.UID)
			require.NoError(t, err)
			second, err := target.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: f.local.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: later.ID, LastEventID: later.ID, EventUIDs: []string{later.UID}, Error: "future clock"})
			require.NoError(t, err)
			_, err = target.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: second.ID, ProjectID: f.local.ID, Actor: "worker"})
			require.NoError(t, err)
			_, afterSecond, err := target.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.local.ID, Title: "after second skip", Author: "worker"})
			require.NoError(t, err)
			require.InDelta(t, time.Now().UnixMilli(), afterSecond.HLCPhysicalMS, 60_000)
		})
	}
}
