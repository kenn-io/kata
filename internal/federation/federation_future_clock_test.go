package federation

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestDirectPushFutureClockQuarantinesBatch(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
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
