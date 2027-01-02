package sqlitestore

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func explainEventQueryPlan(t *testing.T, store *Store, query string, args ...any) string {
	t.Helper()
	rows, err := store.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		lines = append(lines, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(lines, "\n")
}

func TestEventIndexesQueryPlans(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Plan target", Author: "worker",
	})
	require.NoError(t, err)

	baseHLC := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = store.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
INSERT INTO events(
  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at)
SELECT printf('01PL%022d', i), ?, ?, ?, ?, ?,
       CASE WHEN i IN (250, 499) THEN 'issue.reopened'
            WHEN i = 300 THEN 'cron.run.failed'
            ELSE 'issue.commented' END,
       'worker', '{"body":"note"}', ? + i, 0, printf('%064d', i),
       strftime('%Y-%m-%dT%H:%M:%S.000Z', datetime('2026-01-01T00:00:00Z', '+' || (i * 16 * 3600) || ' seconds'))
  FROM n`,
		store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID, baseHLC)
	require.NoError(t, err)

	hwm, err := store.MaxEventID(ctx)
	require.NoError(t, err)

	check := func(t *testing.T, phase string) {
		t.Helper()
		t.Run("digest_in_window_"+phase, func(t *testing.T) {
			q, args := digestInWindowQuery(db.EventsInWindowParams{
				Since:     "2026-07-01T00:00:00.000Z",
				Until:     "2026-07-02T00:00:00.000Z",
				ProjectID: project.ID,
			}, false)
			plan := explainEventQueryPlan(t, store, q, args...)
			t.Logf("DigestInWindow (%s):\n%s", phase, plan)
			require.Contains(t, plan, "idx_events_project_created")
			require.NotContains(t, plan, "SCAN e")
		})

		t.Run("events_after_rare_prefix_"+phase, func(t *testing.T) {
			q, args := eventsAfterQuery(ctx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.reopened"}},
				Limit:      50,
			})
			plan := explainEventQueryPlan(t, store, q, args...)
			t.Logf("EventsAfter rare prefix (%s):\n%s", phase, plan)
			require.Contains(t, plan, "idx_events_project_type_id")
			require.NotContains(t, plan, "idx_events_project ")
			require.NotContains(t, plan, "SCAN e")
		})

		t.Run("events_after_common_prefix_"+phase, func(t *testing.T) {
			q, args := eventsAfterQuery(ctx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.commented"}},
				Limit:      50,
			})
			plan := explainEventQueryPlan(t, store, q, args...)
			t.Logf("EventsAfter common prefix (%s):\n%s", phase, plan)
			require.Contains(t, plan, "idx_events_project_type_id")
			require.NotContains(t, plan, "idx_events_project ")
			require.NotContains(t, plan, "SCAN e")
		})

		t.Run("events_after_dot_prefix_"+phase, func(t *testing.T) {
			q, args := eventsAfterQuery(ctx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"cron.run."}},
				Limit:      50,
			})
			plan := explainEventQueryPlan(t, store, q, args...)
			t.Logf("EventsAfter dot prefix (%s):\n%s", phase, plan)
			require.Contains(t, plan, "idx_events_project_type_id")
			require.NotContains(t, plan, "idx_events_project ")
			require.NotContains(t, plan, "SCAN e")
		})

		t.Run("events_after_exact_types_"+phase, func(t *testing.T) {
			q, args := eventsAfterQuery(ctx, db.EventsAfterParams{
				ProjectID: project.ID,
				ThroughID: hwm,
				Types:     []string{"issue.reopened"},
				Limit:     50,
			})
			plan := explainEventQueryPlan(t, store, q, args...)
			t.Logf("EventsAfter exact types (%s):\n%s", phase, plan)
			require.Contains(t, plan, "idx_events_project_type_id")
			require.NotContains(t, plan, "idx_events_project ")
			require.NotContains(t, plan, "SCAN e")
		})
	}

	check(t, "before_analyze")
	_, err = store.ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)
	check(t, "after_analyze")
}
