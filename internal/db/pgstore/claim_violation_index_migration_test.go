package pgstore_test

import (
	"database/sql"
	"fmt"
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
	seedProjectHistory(t, store, project, 3000)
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
	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, pgstore.Config{Schema: schema})
	_, count, err := store.UnresolvedClaimViolationsForProject(recorder.Context(ctx), project.ID, 5)
	require.NoError(t, err)
	require.Zero(t, count)
	queries := recorder.Queries()
	require.Len(t, queries, 2)
	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	for i, query := range queries {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			plan := explainPreparedPlan(t, conn, fmt.Sprintf("claim_violation_%d_%s", i, mode), mode, capturedQuietPollQuery{query: query.SQL, args: query.Args})
			require.Contains(t, executedIndexNames(plan), "idx_events_claim_violated", "query %d, %s", i, mode)
			require.False(t, plan.hasExecutedSeqScan("events"), "query %d, %s", i, mode)
		}
	}
}
