package daemon_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
)

func TestProjectFederationLegacySkipPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	p, err := store.CreateProject(ctx, "legacy-skip")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 7, HubProjectUID: p.UID, Actor: "sync-agent", PushEnabled: true, Enabled: true})
	require.NoError(t, err)
	q, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: p.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: 7, LastEventID: 9, EventUIDs: []string{"fixture-event"}, Error: "rejected", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "operator", Reason: "fixture skip", Now: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	// Recreate the extra timestamp write made by the old skip implementation.
	_, err = store.ExecContext(ctx, "UPDATE federation_bindings SET last_sync_at=$1 WHERE project_id=$2", "2026-01-02T00:00:00Z", p.ID)
	require.NoError(t, err)
	ts := startTestServer(t, daemon.ServerConfig{DB: store})
	read := func() {
		t.Helper()
		projects := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=federation")))
		require.Len(t, projects, 1)
		require.NotNil(t, projects[0].Federation)
		require.Nil(t, projects[0].Federation.LastSuccessfulSyncAt)
		require.Equal(t, "unknown", projects[0].Federation.ConnectionState)
	}
	read()
	success := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, p.ID, success))
	projects := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=federation")))
	require.Len(t, projects, 1)
	require.NotNil(t, projects[0].Federation.LastSuccessfulSyncAt)
	require.True(t, success.Equal(*projects[0].Federation.LastSuccessfulSyncAt))
	require.Equal(t, "connected", projects[0].Federation.ConnectionState)
}
