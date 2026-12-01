package federation

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
)

func TestDirectPushFutureClockQuarantinesBatch(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, near := range []bool{false, true} {
			name := backend + "/distant"
			if near {
				name = backend + "/elapsed"
			}
			t.Run(name, func(t *testing.T) { checkDirectPushFutureClock(t, backend, near) })
		}
	}
}

func checkDirectPushFutureClock(t *testing.T, backend string, near bool) {
	ctx := t.Context()
	var hub db.Storage
	var hubURL string
	if backend == "postgres" {
		dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		store, err := pgstore.Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		hub = store
		server := daemon.NewServer(daemon.ServerConfig{DB: hub, StartedAt: time.Now().UTC()})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		endpoint := httptest.NewServer(server.Handler())
		t.Cleanup(endpoint.Close)
		hubURL = endpoint.URL
	} else {
		env := testenv.New(t)
		hub, hubURL = env.DB, env.URL
	}
	project, err := hub.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	var spoke interface {
		db.Storage
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
	if backend == "postgres" {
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
	_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: hubURL, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
	require.NoError(t, err)
	grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.InstanceUID(), ProjectID: &project.ID, Capabilities: "push,pull", Actor: "worker"})
	require.NoError(t, err)
	credentials := moveCredentialStore{local.UID: config.FederationCredential{HubURL: hubURL, HubProjectID: project.ID, Token: grant.Token, Actor: "worker"}}
	valid, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "valid", Author: "worker"})
	require.NoError(t, err)
	_, event, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "future", Author: "worker"})
	require.NoError(t, err)
	now := time.Now().UTC()
	event.HLCPhysicalMS = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	if near {
		event.HLCPhysicalMS = now.Add(11 * time.Minute).UnixMilli()
	}
	event.ContentHash, err = db.RemoteEventContentHash(db.RemoteEventFromStored(event))
	require.NoError(t, err)
	_, err = spoke.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=$1,content_hash=$2 WHERE uid=$3`, event.HLCPhysicalMS, event.ContentHash, event.UID)
	require.NoError(t, err)
	binding, err := spoke.FederationBindingByProject(ctx, local.ID)
	require.NoError(t, err)
	require.ErrorContains(t, SyncFederationOnce(ctx, spoke, binding, credentials[local.UID], credentials), event.UID)
	quarantine, err := spoke.ActiveFederationQuarantine(ctx, local.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	require.Contains(t, quarantine.Error, event.UID)
	if near {
		require.Contains(t, quarantine.Error, time.UnixMilli(event.HLCPhysicalMS).UTC().Format(time.RFC3339Nano))
		require.Contains(t, quarantine.Error, "ahead of the hub's clock")
	} else {
		require.Contains(t, quarantine.Error, "2100-01-01T00:00:00Z")
		require.Regexp(t, `is about [0-9]+ years ahead of the hub's clock`, quarantine.Error)
	}
	_, err = hub.IssueByUID(ctx, valid.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, hubEvent, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after refusal", Author: "worker"})
	require.NoError(t, err)
	require.InDelta(t, time.Now().UnixMilli(), hubEvent.HLCPhysicalMS, 60_000)
	if near {
		_, err = spoke.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: quarantine.ID, ProjectID: local.ID, Actor: "worker", Now: now.Add(2 * time.Minute)})
		require.NoError(t, err)
		issue, next, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "after skip", Author: "worker"})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), next.HLCPhysicalMS, 60_000)
		claim, err := spoke.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: local.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: spoke.InstanceUID(), Holder: "worker", ClientKind: "agent"}, ClaimKind: "timed", TTL: time.Hour})
		require.NoError(t, err)
		require.InDelta(t, time.Now().UnixMilli(), claim.Event.HLCPhysicalMS, 60_000)
	}
}
