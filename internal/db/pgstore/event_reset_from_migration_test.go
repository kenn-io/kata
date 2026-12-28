package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestEventResetFromIndexMigrationUpgradesVersion43(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "event_reset_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	dropLaterReadyAndEventIndexes(ctx, t, admin, schema)
	_, err = admin.ExecContext(ctx, `DROP INDEX IF EXISTS event_reset_upgrade.idx_events_reset_from;
DROP INDEX IF EXISTS event_reset_upgrade.idx_issues_uid_prefix;
DROP INDEX IF EXISTS event_reset_upgrade.idx_issues_project_uid_prefix`)
	require.NoError(t, err)
	stampSchemaVersion(ctx, t, admin, "event_reset_upgrade", "43")
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "event_reset_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	require.NoError(t, fresh.Close())
	for _, targetSchema := range []string{schema, "event_reset_fresh"} {
		var definition string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT replace(indexdef, schemaname || '.', '') FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_reset_from'`, targetSchema).Scan(&definition))
		require.Equal(t, `CREATE INDEX idx_events_reset_from ON events USING btree ((((payload)::jsonb ->> 'from_project_uid'::text)), (((payload)::jsonb ->> 'from_short_id'::text))) WHERE (type = 'sync.reset_required'::text)`, definition)
	}
}
