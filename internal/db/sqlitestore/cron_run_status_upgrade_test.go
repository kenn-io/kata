package sqlitestore_test

import (
	"context"
	"database/sql"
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

// cronRunRows returns every cron_runs row's columns as text, keyed by uid.
func cronRunRows(ctx context.Context, t *testing.T, d *sqlitestore.Store) map[string][]sql.NullString {
	t.Helper()
	rows, err := d.QueryContext(ctx, `SELECT * FROM cron_runs`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	require.NoError(t, err)
	out := map[string][]sql.NullString{}
	for rows.Next() {
		values := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		out[values[1].String] = values
	}
	require.NoError(t, rows.Err())
	return out
}

// Contract: a schema 58 database upgrades in place to 59 with every cron run,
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

	// Rebuild cron_runs as schema 58 had it, with the status CHECK.
	legacy := strings.Replace(fresh["cron_runs"], "  status TEXT NOT NULL,", "  status TEXT NOT NULL CHECK (status IN ('running','succeeded','failed','cancelled','unknown')),", 1)
	require.NotEqual(t, fresh["cron_runs"], legacy)
	_, err = d.ExecContext(ctx, `DROP TABLE cron_runs`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, legacy)
	require.NoError(t, err)
	for name, statement := range fresh {
		if name != "cron_runs" && name != "idx_cron_runs_project_skipped" && name != "idx_cron_runs_summary_v2" {
			_, err = d.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_cron_summary_v2; DROP INDEX idx_events_close_idempotency; DROP TABLE cron_access_teams; DROP TABLE cron_access_policies`)
	require.NoError(t, err)
	for i, status := range []string{"running", "failed"} {
		_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,occurrence_key,actor,teammate,executor_label,status,summary_json,revision,created_at,started_at,ended_at,updated_at)
			VALUES(?,?,?,?,?,'worker','reviewer','host-a',?,?,?,?,?,?,?)`,
			"01ARZ3NDEKTSV4RRFFQ69G5FA"+[]string{"X", "Y"}[i], project.ID, cronRunStatusJob, cronRunStatusEvent,
			"occ-"+status, status, `{"version":1,"message":"legacy `+status+`","input_tokens":12}`, 3+i,
			"2026-01-0"+string(rune('2'+i))+"T03:04:05.123456789Z", "2026-01-02T03:04:06Z", "2026-01-02T03:05:06Z", "2026-01-02T03:06:07Z")
		require.NoError(t, err)
	}
	before := cronRunRows(ctx, t, d)
	require.Len(t, before, 2)
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FAZ',?,?,?,'worker','running')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DELETE FROM cron_runs WHERE uid='01ARZ3NDEKTSV4RRFFQ69G5FAZ'`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FB0',?,?,?,'worker','skipped')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.Error(t, err, "schema 58 rejects skipped")
	_, err = d.ExecContext(ctx, `ALTER TABLE api_tokens DROP COLUMN access`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DROP INDEX idx_issue_claims_issue; DROP INDEX idx_pending_claim_requests_issue; DROP INDEX idx_events_claim_violated; UPDATE meta SET value='58' WHERE key='schema_version'`)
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
	assert.Contains(t, fresh, "idx_cron_runs_project_skipped", "a fresh database has the skipped-run index")

	assert.Equal(t, before, cronRunRows(ctx, t, d), "every legacy run keeps all its stored values")
	_, err = d.ExecContext(ctx, `INSERT INTO cron_runs(uid,project_id,job_uid,definition_event_uid,actor,status,ended_at) VALUES('01ARZ3NDEKTSV4RRFFQ69G5FB0',?,?,?,'worker','skipped','2026-01-01T00:00:00Z')`, project.ID, cronRunStatusJob, cronRunStatusEvent)
	require.NoError(t, err)
	var id int64
	require.NoError(t, d.QueryRowContext(ctx, `SELECT id FROM cron_runs WHERE status='skipped'`).Scan(&id))
	assert.Equal(t, int64(4), id, "the AUTOINCREMENT high-water mark survives the rebuild")
}

// stage58 returns a database path stamped schema 58 after prepare runs on it.
func stage58(t *testing.T, prepare func(ctx context.Context, d *sqlitestore.Store)) string {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	for _, name := range []string{"idx_cron_runs_project_skipped", "idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_close_idempotency; DROP TABLE cron_access_teams; DROP TABLE cron_access_policies`)
	require.NoError(t, err)
	prepare(ctx, d)
	_, err = d.ExecContext(ctx, `ALTER TABLE api_tokens DROP COLUMN access`)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `DROP INDEX idx_issue_claims_issue; DROP INDEX idx_pending_claim_requests_issue; DROP INDEX idx_events_claim_violated; UPDATE meta SET value='58' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	return path
}

// Contract: the rebuild refuses a cron_runs table that a foreign key, trigger
// or view references, or whose columns are not the canonical ones, and leaves
// the database at schema 58 with its rows.
func TestUpgradeInPlaceRefusesUnsafeCronRunsRebuild(t *testing.T) {
	cases := map[string]struct {
		prepare func(ctx context.Context, d *sqlitestore.Store)
		message string
	}{
		"foreign key": {func(ctx context.Context, d *sqlitestore.Store) {
			_, err := d.ExecContext(ctx, `CREATE TABLE cron_run_notes (id INTEGER PRIMARY KEY, run_id INTEGER REFERENCES cron_runs(id))`)
			require.NoError(t, err)
		}, "foreign key"},
		"trigger": {func(ctx context.Context, d *sqlitestore.Store) {
			_, err := d.ExecContext(ctx, `CREATE TRIGGER cron_run_audit AFTER INSERT ON cron_runs BEGIN SELECT 1; END`)
			require.NoError(t, err)
		}, "trigger cron_run_audit"},
		"view": {func(ctx context.Context, d *sqlitestore.Store) {
			_, err := d.ExecContext(ctx, `CREATE VIEW cron_run_view AS SELECT uid FROM cron_runs`)
			require.NoError(t, err)
		}, "view cron_run_view"},
		"extra column": {func(ctx context.Context, d *sqlitestore.Store) {
			_, err := d.ExecContext(ctx, `ALTER TABLE cron_runs ADD COLUMN stray TEXT`)
			require.NoError(t, err)
		}, "differ from the canonical columns"},
		"missing column": {func(ctx context.Context, d *sqlitestore.Store) {
			_, err := d.ExecContext(ctx, `ALTER TABLE cron_runs DROP COLUMN summary_json`)
			require.NoError(t, err)
		}, "differ from the canonical columns"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := stage58(t, tc.prepare)
			err := sqlitestore.UpgradeInPlace(ctx, path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.message)
			raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
			require.NoError(t, err)
			defer func() { _ = raw.Close() }()
			var version string
			require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
			assert.Equal(t, "58", version)
		})
	}
}
