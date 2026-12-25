package pgstore_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
)

type capturedQuietPollQuery struct {
	query string
	args  []any
}

type quietPollQueryCapture struct {
	store   *pgstore.Store
	queries []capturedQuietPollQuery
}

func (c *quietPollQueryCapture) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.queries = append(c.queries, capturedQuietPollQuery{query: query, args: append([]any(nil), args...)})
	return c.store.QueryRowContext(ctx, query, args...)
}

func (c *quietPollQueryCapture) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries = append(c.queries, capturedQuietPollQuery{query: query, args: append([]any(nil), args...)})
	return c.store.QueryContext(ctx, query, args...)
}

func seedQuietPollPlanStore(t *testing.T, quietIssues, priorUnrelated, gapUnrelated int) (*pgstore.Store, db.Project, int64, int64) {
	t.Helper()
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	// Keep autoanalyze from racing the explicit before/after statistics checks.
	_, err := store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ALTER TABLE issues SET (autovacuum_enabled=false)`)
	require.NoError(t, err)

	quiet, err := store.CreateProject(ctx, "quiet-project")
	require.NoError(t, err)
	busy, err := store.CreateProject(ctx, "busy-project")
	require.NoError(t, err)
	for _, p := range []db.Project{quiet, busy} {
		_, err = store.EnableProjectFederation(ctx, p.ID, "tester")
		require.NoError(t, err)
	}
	busyIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: busy.ID, Title: "Busy", Author: "tester"})
	require.NoError(t, err)
	if quietIssues > 0 {
		_, err = store.ExecContext(ctx, `
WITH seeded AS (
	INSERT INTO issues(uid, project_id, short_id, title, author)
	SELECT '01M7'||lpad(x::text, 22, '0'), $1, lpad(x::text, 6, '0'), 'Quiet', 'tester'
	FROM generate_series(1, $2::int) AS n(x)
	RETURNING id, uid
)
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT '01M8'||lpad(row_number() OVER (ORDER BY id)::text, 22, '0'), $3, $1, $4, id, uid, 'issue.created', 'tester', '{"title":"Quiet"}', row_number() OVER (ORDER BY id), 0, repeat('a', 64)
FROM seeded
ORDER BY id`, quiet.ID, quietIssues, store.InstanceUID(), quiet.Name)
		require.NoError(t, err)
	}
	appendUnrelated := func(offset, count int) {
		if count <= 0 {
			return
		}
		_, err := store.ExecContext(ctx, `
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT '01M9'||lpad(($1::bigint + x)::text, 22, '0'), $2, $3, $4, $5, 'issue.updated', 'tester', '{}', 1, 0, repeat('b', 64)
FROM generate_series(1, $6::int) AS n(x)`, offset, store.InstanceUID(), busy.ID, busy.Name, busyIssue.UID, count)
		require.NoError(t, err)
	}
	appendUnrelated(0, priorUnrelated)

	// Advance cursor through the quiet project's history and any prior unrelated
	// writes, just as a steady-state spoke does.
	var cursor int64
	for {
		out, err := store.ReadFederation(ctx, db.FederationReadParams{
			ProjectID: quiet.ID,
			Features:  feddb.SupportedEventFeatures,
			AfterID:   cursor,
			Limit:     1000,
		})
		require.NoError(t, err)
		cursor = out.NextAfterID
		if len(out.Events) == 0 {
			break
		}
	}
	appendUnrelated(priorUnrelated, gapUnrelated)
	maxID, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	return store, quiet, cursor, maxID
}

// explainPreparedPlan runs EXPLAIN (ANALYZE, FORMAT JSON) against a prepared
// statement under the requested plan_cache_mode so both custom and cached
// generic plans are verified without relying on whole-database block counters.
func explainPreparedPlan(t *testing.T, conn *sql.Conn, name, mode string, q capturedQuietPollQuery) federationPagePlan {
	t.Helper()
	ctx := t.Context()
	_, err := conn.ExecContext(ctx, "SET plan_cache_mode = "+mode)
	require.NoError(t, err)
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "RESET plan_cache_mode")
	}()
	_, err = conn.ExecContext(ctx, "PREPARE "+name+" AS "+q.query)
	require.NoError(t, err)
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "DEALLOCATE "+name)
	}()
	execClause := "EXECUTE " + name
	if len(q.args) > 0 {
		literals := make([]string, len(q.args))
		for i, arg := range q.args {
			switch v := arg.(type) {
			case int64:
				literals[i] = fmt.Sprintf("%d", v)
			case int:
				literals[i] = fmt.Sprintf("%d", v)
			case int32:
				literals[i] = fmt.Sprintf("%d", v)
			case bool:
				literals[i] = fmt.Sprintf("%t", v)
			case string:
				literals[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
			default:
				t.Fatalf("unsupported EXPLAIN EXECUTE arg %T", arg)
			}
		}
		execClause = fmt.Sprintf("EXECUTE %s(%s)", name, strings.Join(literals, ", "))
	}
	var raw []byte
	require.NoError(t, conn.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+execClause).Scan(&raw))
	var plans []struct{ Plan federationPagePlan }
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	return plans[0].Plan
}

// Quiet steady-state polls must stay bounded regardless of project size or
// prior unrelated history: an idle hub short-circuits at MAX(id), and a busy
// hub with a small gap inspects only the new events rather than probing every
// issue in the quiet project.
func TestQuietFederationPollPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()

	for _, tc := range []struct {
		name           string
		quietIssues    int
		priorUnrelated int
		gapUnrelated   int
		maxEventRows   float64
		maxIssueRows   float64
	}{
		{
			name:         "idle hub",
			quietIssues:  300,
			maxEventRows: 1,
			maxIssueRows: 0,
		},
		{
			name:           "idle hub after writes past cursor",
			quietIssues:    300,
			priorUnrelated: 300,
			maxEventRows:   1,
			maxIssueRows:   0,
		},
		{
			name:           "busy hub small gap",
			quietIssues:    300,
			priorUnrelated: 300,
			gapUnrelated:   2,
			maxEventRows:   3,
			maxIssueRows:   10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, quiet, cursor, maxID := seedQuietPollPlanStore(t, tc.quietIssues, tc.priorUnrelated, tc.gapUnrelated)
			in := db.FederationReadParams{
				ProjectID: quiet.ID,
				Features:  feddb.SupportedEventFeatures,
				AfterID:   cursor,
				Limit:     1000,
			}

			for _, analyzed := range []bool{false, true} {
				if analyzed {
					_, err := store.ExecContext(ctx, `ANALYZE`)
					require.NoError(t, err)
				}
				capture := &quietPollQueryCapture{store: store}
				out, ok, err := feddb.QuietFederationPoll(ctx, capture, in, true)
				require.NoError(t, err)
				require.True(t, ok, "quiet poll should take the fast path")
				require.Empty(t, out.Events)
				require.Equal(t, maxID, out.NextAfterID)
				require.GreaterOrEqual(t, len(capture.queries), 2)

				conn, err := store.Conn(ctx)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })

				for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
					t.Run(fmt.Sprintf("analyzed=%t/%s", analyzed, mode), func(t *testing.T) {
						var eventRows, issueRows float64
						for i, q := range capture.queries {
							stmtName := fmt.Sprintf("quiet_%t_%s_%d", analyzed, mode, i)
							plan := explainPreparedPlan(t, conn, stmtName, mode, q)
							require.False(t, plan.hasExecutedSeqScanOnEvents(), "quiet poll query %d must not Seq Scan events", i)
							eventRows += plan.visitedEvents()
							issueRows += plan.visitedRelation("issues")
						}
						t.Logf("visited events=%.0f issues=%.0f", eventRows, issueRows)
						require.LessOrEqual(t, eventRows, tc.maxEventRows, "quiet poll must not scan unrelated event history")
						require.LessOrEqual(t, issueRows, tc.maxIssueRows, "quiet poll must not scan every project issue on small or empty gaps")
					})
				}
			}
		})
	}
}

// Resuming an empty federation poll after a long gap of unrelated hub writes
// must probe each candidate index directly rather than falling back to a
// forward events_pkey or Seq Scan across the gap, both before and after
// ANALYZE and under both custom and cached generic plans.
func TestResumedFederationPollPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()

	const (
		quietIssues  = 20
		unrelatedGap = 500
	)
	store, quiet, cursor, maxID := seedQuietPollPlanStore(t, quietIssues, 0, unrelatedGap)
	in := db.FederationReadParams{
		ProjectID: quiet.ID,
		Features:  feddb.SupportedEventFeatures,
		AfterID:   cursor,
		Limit:     1000,
	}

	// Verify the production store entrypoint returns an empty resumed page and
	// advances the cursor past the unrelated gap.
	resumed, err := store.ReadFederation(ctx, in)
	require.NoError(t, err)
	require.Empty(t, resumed.Events)
	require.Equal(t, maxID, resumed.NextAfterID)

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := store.ExecContext(ctx, `ANALYZE`)
			require.NoError(t, err)
		}
		capture := &quietPollQueryCapture{store: store}
		out, ok, err := feddb.QuietFederationPoll(ctx, capture, in, true)
		require.NoError(t, err)
		require.True(t, ok, "resumed empty poll should stay on QuietFederationPoll")
		require.Empty(t, out.Events)
		require.Equal(t, maxID, out.NextAfterID)
		require.GreaterOrEqual(t, len(capture.queries), 2)

		conn, err := store.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			t.Run(fmt.Sprintf("analyzed=%t/%s", analyzed, mode), func(t *testing.T) {
				var eventRows float64
				for i, q := range capture.queries {
					stmtName := fmt.Sprintf("resumed_%t_%s_%d", analyzed, mode, i)
					plan := explainPreparedPlan(t, conn, stmtName, mode, q)
					require.False(t, plan.hasExecutedSeqScanOnEvents(), "resumed poll query %d must not Seq Scan events", i)
					require.False(t, plan.hasExecutedEventsPKeyForwardScan(), "resumed poll query %d must not scan events_pkey forward across unrelated gaps", i)
					eventRows += plan.visitedEvents()
				}
				t.Logf("visited events=%.0f across %d-event unrelated gap (%d quiet issues)", eventRows, unrelatedGap, quietIssues)
				require.LessOrEqual(t, eventRows, float64(quietIssues+10), "resumed poll must skip the unrelated event gap")
			})
		}
	}
}
