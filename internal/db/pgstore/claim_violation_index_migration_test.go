package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimViolationIndexMigrationVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "claim_violation_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	index := func(schema string) string {
		t.Helper()
		var definition string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT COALESCE(max(replace(indexdef,$1||'.','')),'') FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_claim_violated'`, schema).Scan(&definition))
		return definition
	}
	fresh := index(schema)
	require.NotEmpty(t, fresh)
	stampSchemaVersion(ctx, t, admin, schema, "62")
	require.Empty(t, index(schema))
	store, err = pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, index(schema))
	_, count, err := store.UnresolvedClaimViolationsForProject(ctx, project.ID, 5)
	require.NoError(t, err)
	require.Zero(t, count)
}
