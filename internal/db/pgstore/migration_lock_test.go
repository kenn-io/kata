package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestMigrationLockHeldWithConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	held, err := pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.False(t, held)

	migrator, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = migrator.Close() })

	// Verify the probe released its shared lock by taking the exclusive lock
	// non-blockingly on another connection.
	tx, err := migrator.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var exclusiveAcquired bool
	require.NoError(t, tx.QueryRowContext(ctx,
		`SELECT pg_try_advisory_xact_lock(hashtextextended('kata:pgstore:migrations', 0))`).Scan(&exclusiveAcquired))
	require.True(t, exclusiveAcquired, "MigrationLockHeldWithConfig must release its shared lock")

	held, err = pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.True(t, held)

	require.NoError(t, tx.Rollback())

	held, err = pgstore.MigrationLockHeldWithConfig(ctx, dsn, pgstore.DefaultConfig())
	require.NoError(t, err)
	require.False(t, held)
}
