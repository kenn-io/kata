package federation

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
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
)

type futureClockFixture struct {
	hub            db.Storage
	spoke          *sqlitestore.Store
	project, local db.Project
	binding        db.FederationBinding
	credential     config.FederationCredential
	credentials    moveCredentialStore
}

func newFutureClockFixture(t *testing.T, backend string) futureClockFixture {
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
	spoke, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke.db"))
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
			hash, err := db.EventContentHash(db.EventHashInput{UID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat), Payload: jsontext.Value(event.Payload)})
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
