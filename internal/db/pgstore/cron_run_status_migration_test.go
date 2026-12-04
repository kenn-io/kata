package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// Contract: schema 56 upgrades to 57 by dropping the cron_runs status
// constraint, keeping existing runs and accepting a skipped run, and ends with
// the same constraints as a fresh install.
func TestCronRunStatusMigrationUpgradesVersion56(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "cron_run_status_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "status-upgrade")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	restoreCronRunStatusCheck(ctx, t, admin, schema)
	const insert = `INSERT INTO cron_run_status_upgrade.cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status,ended_at) VALUES($1,$2,'01ARZ3NDEKTSV4RRFFQ69G5FAV','01ARZ3NDEKTSV4RRFFQ69G5FAW','worker',$3,'2026-01-01T00:00:00Z')`
	_, err = admin.ExecContext(ctx, insert, "01ARZ3NDEKTSV4RRFFQ69G5FAX", project.ID, "failed")
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, insert, "01ARZ3NDEKTSV4RRFFQ69G5FAY", project.ID, "skipped")
	require.Error(t, err, "schema 56 rejects skipped")
	_, err = admin.ExecContext(ctx, `UPDATE cron_run_status_upgrade.meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	_, err = admin.ExecContext(ctx, insert, "01ARZ3NDEKTSV4RRFFQ69G5FAY", project.ID, "skipped")
	require.NoError(t, err)
	var count int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM cron_run_status_upgrade.cron_runs`).Scan(&count))
	assert.Equal(t, 2, count)

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "cron_run_status_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	constraints := func(schema string) []string {
		rows, err := admin.QueryContext(ctx, `SELECT conname FROM pg_constraint WHERE conrelid=(quote_ident($1)||'.cron_runs')::regclass ORDER BY conname`, schema)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}
	assert.Equal(t, constraints("cron_run_status_fresh"), constraints(schema))
	assert.NotContains(t, constraints(schema), "cron_runs_status_check")
}
