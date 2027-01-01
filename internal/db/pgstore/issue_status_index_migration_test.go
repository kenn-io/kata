package pgstore_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// Contract: schema 75 upgrades to 76 by adding the status history index,
// matching a fresh install. Reading the status history of an issue with many
// other edits then uses that index, under custom and generic plans, and still
// finds closes made before the upgrade.
func TestIssueStatusIndexMigrationUpgradeVersion75(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "issue_status_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared table", Author: "worker"})
	require.NoError(t, err)
	_, closed, _, err := store.CloseIssue(ctx, issue.ID, "done", "worker", "closed before the upgrade", nil)
	require.NoError(t, err)
	seedProjectHistory(t, store, project, 3000)
	_, err = store.ExecContext(ctx, `UPDATE events SET issue_id = $1, issue_uid = $2 WHERE type = 'issue.metadata_updated'`, issue.ID, issue.UID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ANALYZE events`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	index := func() string {
		t.Helper()
		var definition string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT COALESCE(max(indexdef),'') FROM pg_indexes WHERE schemaname=$1 AND indexname='idx_events_issue_status'`, schema).Scan(&definition))
		return definition
	}
	fresh := index()
	require.NotEmpty(t, fresh)
	stampSchemaVersion(ctx, t, admin, schema, "75")
	require.Empty(t, index())

	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, index(), "migrated and fresh schemas must agree")

	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, pgstore.Config{Schema: schema})
	events, err := store.EventsAfter(recorder.Context(ctx), db.EventsAfterParams{IssueUID: issue.UID, StatusHistory: true, Limit: 1000})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, []string{created.UID, closed.UID}, []string{events[0].UID, events[1].UID})
	queries := recorder.Queries()
	require.NotEmpty(t, queries)
	conn, err := store.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		plan := explainPreparedPlan(t, conn, fmt.Sprintf("issue_status_%s", mode), mode,
			capturedQuietPollQuery{query: queries[0].SQL, args: queries[0].Args})
		require.Contains(t, executedIndexNames(plan), "idx_events_issue_status", mode)
		require.False(t, plan.hasExecutedSeqScan("events"), mode)
	}
}
