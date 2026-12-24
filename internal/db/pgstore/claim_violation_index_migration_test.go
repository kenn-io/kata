package pgstore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/uid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestClaimViolationIndexMigrationUpgradeVersion62(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "claim_violation_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	seedProjectHistory(t, store, project, 3000)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	seedProjectHistory(t, store, other, 3000)
	for _, p := range []db.Project{project, other} {
		for i := range 30 {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: fmt.Sprintf("Issue %d", i), Author: "worker"})
			require.NoError(t, err)
			types := []string{"claim.acquired", "claim.violated"}
			if i%2 == 0 {
				types = append(types, "claim.released", "claim.violated")
			}
			for _, eventType := range types {
				id, err := uid.New()
				require.NoError(t, err)
				_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash) VALUES($1,$2,$3,$4,$5,$6,$7,'worker','{}',1,0,$8)`, id, store.InstanceUID(), p.ID, p.Name, issue.ID, issue.UID, eventType, strings.Repeat("c", 64))
				require.NoError(t, err)
			}
		}
	}
	_, err = store.ExecContext(ctx, `ANALYZE events`)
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
	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, pgstore.Config{Schema: schema})
	_, count, err := store.UnresolvedClaimViolationsForProject(recorder.Context(ctx), project.ID, 5)
	require.NoError(t, err)
	require.EqualValues(t, 30, count)
	queries := recorder.Queries()
	require.Len(t, queries, 2)
	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	for i, query := range queries {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			plan := explainPreparedPlan(t, conn, fmt.Sprintf("claim_violation_%d_%s", i, mode), mode, capturedQuietPollQuery{query: query.SQL, args: query.Args})
			require.Contains(t, executedIndexNames(plan), "idx_events_claim_violated", "query %d, %s", i, mode)
			require.NotContains(t, executedIndexNames(plan), "idx_events_project", "query %d, %s", i, mode)
			require.False(t, plan.hasExecutedSeqScan("events"), "query %d, %s", i, mode)
		}
	}
}
