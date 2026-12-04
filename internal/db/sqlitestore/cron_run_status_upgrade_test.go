package sqlitestore_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

const (
	cronRunStatusJob   = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	cronRunStatusEvent = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
)

// schemaEntries returns sql by name for the cron_runs table and its indexes.
func schemaEntries(ctx context.Context, t *testing.T, d *sqlitestore.Store) map[string]string {
	t.Helper()
	rows, err := d.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE tbl_name='cron_runs' AND sql IS NOT NULL`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	entries := map[string]string{}
	for rows.Next() {
		var name, statement string
		require.NoError(t, rows.Scan(&name, &statement))
		entries[name] = statement
	}
	require.NoError(t, rows.Err())
	return entries
}

// Contract: a schema 56 database upgrades in place to 57 with every cron run,
// the id sequence, and both run indexes kept, accepts a skipped run
// afterwards, and ends with the same cron_runs DDL as a fresh database.
func TestUpgradeInPlaceRebuildsCronRunsWithoutStatusCheck(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	fresh := schemaEntries(ctx, t, d)
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	// Rebuild cron_runs as schema 56 had it, with the status CHECK.
	legacy := strings.Replace(fresh["cron_runs"], "  status TEXT NOT NULL,", "  status TEXT NOT NULL CHECK (status IN ('running','succeeded','failed','cancelled','unknown')),", 1)
	require.NotEqual(t, fresh["cron_runs"], legacy)
	_, err = d.ExecContext(ctx, `DROP TABLE cron_runs`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, legacy)
	require.NoError(t, err)
	for name, statement := range fresh {
		if name != "cron_runs" {
			_, err = d.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	for _, status := range []string{"running", "failed"} {
		_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status) VALUES(?,?,?,?,'worker',?)`,
			"01ARZ3NDEKTSV4RRFFQ69G5FA"+map[string]string{"running": "X", "failed": "Y"}[status], project.ID, cronRunStatusJob, cronRunStatusEvent, status)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FAZ',?,?,?,'worker','running')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DELETE FROM cron_runs WHERE uid='01ARZ3NDEKTSV4RRFFQ69G5FAZ'`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FB0',?,?,?,'worker','skipped')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.Error(t, err, "schema 56 rejects skipped")
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))

	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	assert.Equal(t, fresh, schemaEntries(ctx, t, d), "upgraded cron_runs and indexes match a fresh database")
	assert.Contains(t, fresh, "idx_cron_runs_project_time")
	assert.Contains(t, fresh, "idx_cron_runs_job_time")

	var count int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT COUNT(*) FROM cron_runs WHERE status IN ('running','failed')`).Scan(&count))
	assert.Equal(t, 2, count)
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status,ended_at) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FB0',?,?,?,'worker','skipped','2026-01-01T00:00:00Z')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.NoError(t, err)
	var id int64
	require.NoError(t, d.QueryRowContext(ctx, `SELECT id FROM cron_runs WHERE status='skipped'`).Scan(&id))
	assert.Equal(t, int64(4), id, "the AUTOINCREMENT high-water mark survives the rebuild")
}
