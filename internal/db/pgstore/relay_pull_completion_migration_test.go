package pgstore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestRelayPullCompletionMigration(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "relay_completion_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "relay-upgrade")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	old := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, project.ID, old))
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `ALTER TABLE relay_completion_upgrade.federation_sync_status DROP COLUMN last_relay_pull_success_at`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `UPDATE relay_completion_upgrade.meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	status, err := upgraded.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, &old, status.LastPullSuccessAt)
	require.Nil(t, status.LastRelayPullSuccessAt)
	completed := old.Add(time.Hour)
	require.NoError(t, upgraded.RecordFederationRelayPullSuccess(ctx, project.ID, completed, completed))
	status, err = upgraded.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, &completed, status.LastRelayPullSuccessAt)
}
