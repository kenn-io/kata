package crondb

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func sqliteCronPlan(t *testing.T, query string, args ...any) string {
	t.Helper()
	pool, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	schema, err := os.ReadFile("../sqlitestore/schema.sql")
	require.NoError(t, err)
	_, err = pool.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	rows, err := pool.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+query, args...)
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	return strings.Join(plan, "\n")
}

// Snapshot capture runs inside federation write transactions. It must read
// only the project's cron events, not its whole issue and comment history.
func TestRetainedWorkflowSnapshotCheckReadsOnlyCronEvents(t *testing.T) {
	plan := sqliteCronPlan(t, retainedWorkflowSnapshotSQL, 1)
	require.Contains(t, plan, "USING INDEX idx_events_project_cron", "plan: %s", plan)
}

// Workflow reads check exact revisions. They must look those revisions up by
// key instead of reading every cron event, including run observations.
func TestWorkflowRevisionSupportLooksUpRevisions(t *testing.T) {
	plan := sqliteCronPlan(t, cronRetainedWorkflowRevisionQuery(false), 1, `["01ARZ3NDEKTSV4RRFFQ69G5FAV"]`, `["01ARZ3NDEKTSV4RRFFQ69G5FAW"]`)
	require.Contains(t, plan, "sqlite_autoindex_events", "plan: %s", plan)
	require.Contains(t, plan, "idx_events_cron_run_uid", "plan: %s", plan)
	require.NotContains(t, plan, "USING INDEX idx_events_project_cron (project_id=?)", "plan: %s", plan)
}

// Restored held workflow detection runs on every workflow list. It must seek
// workflow definition event types in idx_events_cron_run_uid instead of
// scanning every cron.run.* observation for the project.
func TestRestoredHeldWorkflowsUsesCronTypeIndex(t *testing.T) {
	plan := sqliteCronPlan(t, restoredWorkflowEventsSQL(false), 1)
	require.Contains(t, plan, "idx_events_cron_run_uid", "plan: %s", plan)
	require.NotContains(t, plan, "USING INDEX idx_events_project_cron (project_id=?)", "plan: %s", plan)
}
