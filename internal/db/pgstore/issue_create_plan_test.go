package pgstore_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

// Creating an issue must stay independent of ordinary project event history:
// every SELECT against events executed during CreateIssue (move-history lookup,
// reset-reference lookup, HLC read, and post-insert readback) must execute
// through an index without sequentially scanning events, both before and after
// ANALYZE and under both custom and cached generic plans.
func TestCreateIssueHistoryPlan(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()

	store, dsn := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	recorder := pgstore.AttachQueryRecorderForTest(t, store, dsn, conformanceConfig())

	// Keep autoanalyze from racing the explicit before/after statistics checks.
	_, err := store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ALTER TABLE issues SET (autovacuum_enabled=false)`)
	require.NoError(t, err)

	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	historyIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		UID:       "01M60000000000000000000000",
		Title:     "History a",
		Author:    "agent",
	})
	require.NoError(t, err)

	const historyEvents = 500
	_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT '01M4'||lpad(x::text,22,'0'),$1,$2,$3,$4,$5,'issue.updated','agent',
CASE x%2 WHEN 1 THEN '{"old_title":"History a","title":"History b"}' ELSE '{"old_title":"History b","title":"History a"}' END,
x,0,lpad(to_hex(x),64,'0') FROM generate_series(1,$6::int) AS n(x)`,
		store.InstanceUID(), project.ID, project.Name, historyIssue.ID, historyIssue.UID, historyEvents)
	require.NoError(t, err)

	// A real move keeps PostgreSQL's reset-history join from ending at an empty move index.
	target, err := store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       historyIssue.ID,
		FromProjectID: project.ID,
		ToProjectID:   target.ID,
		IfMatchRev:    historyIssue.Revision,
		Actor:         "agent",
	})
	require.NoError(t, err)

	for i, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := store.ExecContext(ctx, `ANALYZE events, issues, purge_log`)
			require.NoError(t, err)
		}
		recorder.Reset()
		issueUID := fmt.Sprintf("01M5%022d", i+1)
		created, _, err := store.CreateIssue(recorder.Context(ctx), db.CreateIssueParams{
			ProjectID: project.ID,
			UID:       issueUID,
			Title:     "New issue",
			Author:    "agent",
		})
		require.NoError(t, err)

		var eventQueries []capturedQuietPollQuery
		var sawMoveLookup, sawResetLookup, sawHLC bool
		for _, q := range recorder.Queries() {
			trimmed := strings.TrimSpace(q.SQL)
			if !strings.HasPrefix(strings.ToUpper(trimmed), "SELECT") {
				continue
			}
			if !strings.Contains(trimmed, "FROM events") && !strings.Contains(trimmed, "JOIN events") {
				continue
			}
			if strings.Contains(trimmed, "e.type='issue.moved'") {
				sawMoveLookup = true
			}
			if strings.Contains(trimmed, "sync.reset_required") {
				sawResetLookup = true
			}
			if strings.Contains(trimmed, "hlc_physical_ms") {
				sawHLC = true
			}
			// Substitute the just-created short_id with an unused candidate so
			// MovedIssueUID's NOT EXISTS(issues) guard evaluates to true during
			// post-commit EXPLAIN ANALYZE just as it did before INSERT INTO issues.
			args := make([]any, len(q.Args))
			for j, arg := range q.Args {
				if s, ok := arg.(string); ok && s == created.ShortID {
					args[j] = "zzzz"
					continue
				}
				args[j] = arg
			}
			eventQueries = append(eventQueries, capturedQuietPollQuery{query: trimmed, args: args})
		}
		require.True(t, sawMoveLookup, "expected CreateIssue to check move history on events")
		require.True(t, sawResetLookup, "expected CreateIssue to check reset references on events")
		require.True(t, sawHLC, "expected CreateIssue to read latest HLC from events")

		conn, err := store.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			t.Run(fmt.Sprintf("analyzed=%t/%s", analyzed, mode), func(t *testing.T) {
				var totalEventRows float64
				for qIdx, q := range eventQueries {
					stmtName := fmt.Sprintf("create_issue_%t_%s_%d", analyzed, mode, qIdx)
					plan := explainPreparedPlan(t, conn, stmtName, mode, q)
					require.False(t, plan.hasExecutedSeqScan("events"), "CreateIssue query %d must not Seq Scan events: %s", qIdx, q.query)
					executed := plan.executedNodesOn("events")
					require.NotEmpty(t, executed, "CreateIssue query %d must execute its events lookup rather than short-circuiting: %s", qIdx, q.query)
					for _, node := range executed {
						require.NotEmpty(t, node.IndexName, "CreateIssue query %d must reach events via an index: %s", qIdx, q.query)
					}
					totalEventRows += plan.visitedEvents()
				}
				t.Logf("visited events=%.0f across %d history events (%d queries)", totalEventRows, historyEvents, len(eventQueries))
				require.LessOrEqual(t, totalEventRows, float64(10), "CreateIssue must not scan ordinary project event history")
			})
		}
	}
}
