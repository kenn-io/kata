package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

var cronSummaryIndexNames = []string{"idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"}

// dropSchema58CronSummaryIndexes returns a fresh schema's indexes to their
// schema 57 shape.
func dropSchema58CronSummaryIndexes(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	for _, name := range cronSummaryIndexNames {
		_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %s.%s`, schema, name)) // #nosec G201 -- schema and name are fixed test identifiers.
		require.NoError(t, err)
	}
}

// cronSummaryIndexes returns the schema's summary index definitions by name.
func cronSummaryIndexes(ctx context.Context, t *testing.T, admin *sql.DB, schema string) map[string]string {
	t.Helper()
	rows, err := admin.QueryContext(ctx, `SELECT indexname, replace(indexdef,$1||'.','') FROM pg_indexes WHERE schemaname=$1 AND indexname = ANY($2)`, schema, cronSummaryIndexNames)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, definition string
		require.NoError(t, rows.Scan(&name, &definition))
		out[name] = definition
	}
	require.NoError(t, rows.Err())
	return out
}

// Contract: schema 57 upgrades to 58 by building both partial summary indexes
// from existing rows, matching a fresh install, and a project's required
// features stay exact: v1 history needs only cron_v1, and existing structured
// evidence still needs cron_run_summary_v2.
func TestCronSummaryIndexesMigrationUpgradesVersion57(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "cron_summary_index_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	observe := func(project db.Project, summary cron.Summary) {
		t.Helper()
		workflow, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
		require.NoError(t, err)
		job, _, err := store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: "worker", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
		require.NoError(t, err)
		for range 3 {
			id, err := uid.New()
			require.NoError(t, err)
			_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: cron.Summary{Version: 1, Message: "reason: timeout"}})
			require.NoError(t, err)
		}
		id, err := uid.New()
		require.NoError(t, err)
		_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, Actor: "worker", JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Status: "failed", Summary: summary})
		require.NoError(t, err)
	}
	legacy, err := store.CreateProject(ctx, "legacy-project")
	require.NoError(t, err)
	observe(legacy, cron.Summary{Version: 1, Message: "plain"})
	structured, err := store.CreateProject(ctx, "structured-project")
	require.NoError(t, err)
	observe(structured, cron.Summary{Version: 1, Reason: "agent_quota"})
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	dropSchema58CronSummaryIndexes(ctx, t, admin, schema)
	_, err = admin.ExecContext(ctx, `UPDATE cron_summary_index_upgrade.meta SET value='57' WHERE key='schema_version'`)
	require.NoError(t, err)

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	for project, want := range map[db.Project]string{
		legacy:     db.CronEventFeature,
		structured: db.MergeEventFeatures(db.CronRunSummaryV2Feature, db.CronEventFeature),
	} {
		features, err := db.ProjectRequiredEventFeatures(ctx, upgraded, project.UID, true)
		require.NoError(t, err)
		assert.Equal(t, want, features, project.Name)
	}

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "cron_summary_index_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	migrated := cronSummaryIndexes(ctx, t, admin, schema)
	require.Len(t, migrated, len(cronSummaryIndexNames))
	assert.Equal(t, cronSummaryIndexes(ctx, t, admin, "cron_summary_index_fresh"), migrated, "migrated and fresh schemas must agree")
}
