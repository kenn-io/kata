package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestMigrationLockHeldWithConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	held, err := pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.False(t, held)

	migrator, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = migrator.Close() })

	tx, err := migrator.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kata:pgstore:migrations', 0))`)
	require.NoError(t, err)

	held, err = pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.True(t, held)

	require.NoError(t, tx.Rollback())

	held, err = pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.False(t, held)
}
