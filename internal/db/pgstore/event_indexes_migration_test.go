package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// Contract: schema 79 upgrades to 80 by adding idx_events_project_created and
// idx_events_project_type_id, matching a fresh install. On a busy project,
// DigestInWindow and EventsInWindow use idx_events_project_created, and
// project-scoped EventsAfter with type prefix or exact type filters uses
// idx_events_project_type_id under both custom and generic plans while finding
// pre-upgrade events.
func TestEventWindowAndTypeIndexesMigrationUpgradeVersion79(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	const schema = "event_indexes_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)

	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Pre-upgrade subject", Author: "worker",
	})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "closed before upgrade", nil)
	require.NoError(t, err)
	_, reopened, _, err := store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)

	// Seed 500 events with ~1.5 KiB payloads spread across 333 days so PostgreSQL's
	// cost model evaluates real multi-page index selectivity, plus one rare event.
	baseHLC := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = store.ExecContext(ctx, `
INSERT INTO events(
  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at)
SELECT '01PG' || lpad(i::text, 22, '0'), $1, $2, $3, $4, $5,
       CASE WHEN i = 250 THEN 'cron.run.failed' ELSE 'issue.commented' END,
       'worker', '{"body":"' || repeat('x', 1500) || '"}', $6::bigint + i, 0, lpad(i::text, 64, '0'),
       to_char(timestamp '2026-01-01 00:00:00' + (i * interval '16 hours'), 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
  FROM generate_series(1, 500) AS i`,
		store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID, baseHLC)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ANALYZE events`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	indexDef := func(name string) string {
		t.Helper()
		var def string
		require.NoError(t, admin.QueryRowContext(ctx,
			`SELECT COALESCE(max(indexdef),'') FROM pg_indexes WHERE schemaname=$1 AND indexname=$2`,
			schema, name).Scan(&def))
		return def
	}
	freshCreated := indexDef("idx_events_project_created")
	freshTypeID := indexDef("idx_events_project_type_id")
	require.NotEmpty(t, freshCreated)
	require.NotEmpty(t, freshTypeID)

	stampSchemaVersion(ctx, t, admin, schema, "79")
	require.Empty(t, indexDef("idx_events_project_created"))
	require.Empty(t, indexDef("idx_events_project_type_id"))

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, freshCreated, indexDef("idx_events_project_created"), "migrated and fresh schemas must agree")
	require.Equal(t, freshTypeID, indexDef("idx_events_project_type_id"), "migrated and fresh schemas must agree")

	hwm, err := upgraded.MaxEventID(ctx)
	require.NoError(t, err)
	conn, err := upgraded.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	assertPlans := func(t *testing.T, label, wantIndex string, maxFiltered float64, run func(ctx context.Context)) {
		t.Helper()
		recorder := pgstore.AttachQueryRecorderForTest(t, upgraded, dsn, pgstore.Config{Schema: schema})
		run(recorder.Context(ctx))
		queries := recorder.Queries()
		require.NotEmpty(t, queries, label)
		q := queries[len(queries)-1]
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			plan := explainPreparedPlan(t, conn, fmt.Sprintf("%s_%s", label, mode), mode,
				capturedQuietPollQuery{query: q.SQL, args: q.Args})
			require.Contains(t, executedIndexNames(plan), wantIndex, "%s (%s)", label, mode)
			require.False(t, plan.hasExecutedSeqScan("events"), "%s (%s)", label, mode)
			require.LessOrEqual(t, maxFilteredOnEvents(plan), maxFiltered, "%s (%s): unexpected filtered scan on events", label, mode)
		}
	}

	t.Run("digest_in_window", func(t *testing.T) {
		assertPlans(t, "digest_in_window", "idx_events_project_created", 0, func(runCtx context.Context) {
			res, err := upgraded.DigestInWindow(runCtx, db.EventsInWindowParams{
				Since:     "2026-06-01T00:00:00.000Z",
				Until:     "2026-06-02T00:00:00.000Z",
				ProjectID: project.ID,
			})
			require.NoError(t, err)
			require.Positive(t, res.EventCount)
		})
	})

	t.Run("events_in_window", func(t *testing.T) {
		assertPlans(t, "events_in_window", "idx_events_project_created", 0, func(runCtx context.Context) {
			ev, err := upgraded.EventsInWindow(runCtx, db.EventsInWindowParams{
				Since:     "2026-06-01T00:00:00.000Z",
				Until:     "2026-06-02T00:00:00.000Z",
				ProjectID: project.ID,
			})
			require.NoError(t, err)
			require.NotEmpty(t, ev)
		})
	})

	t.Run("events_after_rare_prefix", func(t *testing.T) {
		assertPlans(t, "events_after_rare_prefix", "idx_events_project_type_id", 0, func(runCtx context.Context) {
			ev, err := upgraded.EventsAfter(runCtx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.reopened"}},
				Limit:      50,
			})
			require.NoError(t, err)
			require.Len(t, ev, 1)
			require.Equal(t, reopened.UID, ev[0].UID)
		})
	})

	t.Run("events_after_common_prefix", func(t *testing.T) {
		assertPlans(t, "events_after_common_prefix", "idx_events_project_type_id", 10, func(runCtx context.Context) {
			ev, err := upgraded.EventsAfter(runCtx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.commented"}},
				Limit:      10,
			})
			require.NoError(t, err)
			require.Len(t, ev, 10)
		})
	})

	t.Run("events_after_dot_prefix", func(t *testing.T) {
		assertPlans(t, "events_after_dot_prefix", "idx_events_project_type_id", 0, func(runCtx context.Context) {
			ev, err := upgraded.EventsAfter(runCtx, db.EventsAfterParams{
				ProjectID:  project.ID,
				ThroughID:  hwm,
				TypeFilter: db.EventTypeFilter{Prefixes: []string{"cron.run."}},
				Limit:      50,
			})
			require.NoError(t, err)
			require.Len(t, ev, 1)
			require.Equal(t, "cron.run.failed", ev[0].Type)
		})
	})

	t.Run("events_after_exact_types", func(t *testing.T) {
		assertPlans(t, "events_after_exact_types", "idx_events_project_type_id", 0, func(runCtx context.Context) {
			ev, err := upgraded.EventsAfter(runCtx, db.EventsAfterParams{
				ProjectID: project.ID,
				ThroughID: hwm,
				Types:     []string{"issue.reopened"},
				Limit:     50,
			})
			require.NoError(t, err)
			require.Len(t, ev, 1)
			require.Equal(t, reopened.UID, ev[0].UID)
		})
	})
}

func maxFilteredOnEvents(plan federationPagePlan) float64 {
	var maxFiltered float64
	if plan.Relation == "events" && plan.Loops > 0 && plan.Filtered > maxFiltered {
		maxFiltered = plan.Filtered
	}
	for _, child := range plan.Plans {
		if n := maxFilteredOnEvents(child); n > maxFiltered {
			maxFiltered = n
		}
	}
	return maxFiltered
}
