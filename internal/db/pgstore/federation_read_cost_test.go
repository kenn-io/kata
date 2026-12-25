package pgstore_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kit/search/sqlquery"
)

func seedReadFederationQuiet(t testing.TB, unrelated int) (*pgstore.Store, db.Project, db.Issue, int64) {
	t.Helper()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "quiet-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Quiet issue", Author: "tester"})
	require.NoError(t, err)
	busy, err := store.CreateProject(t.Context(), "busy-project")
	require.NoError(t, err)
	after, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	// Keep autoanalyze from racing the explicit before/after statistics checks.
	_, err = store.ExecContext(t.Context(), `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT lpad(x::text,26,'0'),$1,$2,'busy-project','project.metadata_updated','tester','{}',1,0,repeat('a',64)
 FROM generate_series(1,$3::int) n(x)`, store.InstanceUID(), busy.ID, unrelated)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES('00000000000000000000999999',$1,$2,'quiet-project',$3,'sync.reset_required','tester','{}',1,0,$4)`, store.InstanceUID(), project.ID, issue.UID, strings.Repeat("a", 64))
	require.NoError(t, err)
	return store, project, issue, after
}

// Quiet polls must cost only the project's own history and issue seeks,
// with the normal planner and the same projection used by ReadFederation.
func TestReadFederationQuietPageBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	store, project, issue, after := seedReadFederationQuiet(t, 5_000)

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := store.ExecContext(t.Context(), `ANALYZE`)
			require.NoError(t, err)
		}
		for _, subject := range []string{"", issue.UID} {
			t.Run(fmt.Sprintf("analyzed=%t/issue=%t", analyzed, subject != ""), func(t *testing.T) {
				tx, err := store.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				var visited float64
				events, err := db.ReadFederationEventPage(t.Context(), tx, project, subject, after, 200, true, explainedEventPage(t, tx, &visited))
				require.NoError(t, err)
				require.Empty(t, events)
				t.Logf("%.0f event rows visited", visited)
				require.LessOrEqual(t, visited, float64(300), "quiet polls must skip unrelated event history")
			})
		}
	}
}

func BenchmarkReadFederationQuiet(b *testing.B) {
	store, project, issue, after := seedReadFederationQuiet(b, 200_000)
	_, err := store.ExecContext(b.Context(), `ANALYZE`)
	require.NoError(b, err)
	for _, subject := range []string{"", issue.UID} {
		b.Run(fmt.Sprintf("issue=%t", subject != ""), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				result, err := store.ReadFederation(b.Context(), db.FederationReadParams{ProjectID: project.ID, IssueUID: subject, AfterID: after, Limit: 1000, Features: db.SupportedEventFeatures})
				require.NoError(b, err)
				require.Empty(b, result.Events)
			}
		})
	}
}

// explainedEventPage runs each page query with the production projection and
// adds the event rows its plan visited.
func explainedEventPage(t *testing.T, tx *sql.Tx, visited *float64) func(string, ...any) ([]db.Event, error) {
	return func(where string, args ...any) ([]db.Event, error) {
		query := pgstore.EventSelectForTest + where //nolint:gosec // G202: helper-built SQL; values stay bound.
		var raw []byte
		require.NoError(t, tx.QueryRowContext(t.Context(), `EXPLAIN (ANALYZE, FORMAT JSON) `+query, args...).Scan(&raw))
		var plans []struct{ Plan federationPagePlan }
		require.NoError(t, json.Unmarshal(raw, &plans))
		*visited += plans[0].Plan.visitedEvents()
		return (sqlquery.Query{SQL: query, Args: args}).All(t.Context(), tx, func(rows *sql.Rows) (db.Event, error) { return pgstore.ScanEventForTest(rows) })
	}
}

type federationPagePlan struct {
	NodeType  string               `json:"Node Type"`
	Relation  string               `json:"Relation Name"`
	IndexName string               `json:"Index Name"`
	IndexCond string               `json:"Index Cond"`
	ScanDir   string               `json:"Scan Direction"`
	Rows      float64              `json:"Actual Rows"`
	Loops     float64              `json:"Actual Loops"`
	Filtered  float64              `json:"Rows Removed by Filter"`
	Rechecked float64              `json:"Rows Removed by Index Recheck"`
	Plans     []federationPagePlan `json:"Plans"`
}

func (p federationPagePlan) visitedEvents() float64 {
	return p.visitedRelation("events")
}

func (p federationPagePlan) visitedRelation(relation string) float64 {
	var rows float64
	if p.Relation == relation {
		rows = (p.Rows + p.Filtered + p.Rechecked) * p.Loops
	}
	for _, child := range p.Plans {
		rows += child.visitedRelation(relation)
	}
	return rows
}

func (p federationPagePlan) hasSeqScanOnEvents() bool {
	if p.NodeType == "Seq Scan" && p.Relation == "events" {
		return true
	}
	for _, child := range p.Plans {
		if child.hasSeqScanOnEvents() {
			return true
		}
	}
	return false
}

func (p federationPagePlan) hasExecutedSeqScan(relation string) bool {
	if p.NodeType == "Seq Scan" && p.Relation == relation && p.Loops > 0 {
		return true
	}
	for _, child := range p.Plans {
		if child.hasExecutedSeqScan(relation) {
			return true
		}
	}
	return false
}

func (p federationPagePlan) hasExecutedSeqScanOnEvents() bool {
	return p.hasExecutedSeqScan("events")
}

func (p federationPagePlan) executedNodesOn(relation string) []federationPagePlan {
	var out []federationPagePlan
	if p.Relation == relation && p.Loops > 0 {
		out = append(out, p)
	}
	for _, child := range p.Plans {
		out = append(out, child.executedNodesOn(relation)...)
	}
	return out
}

func (p federationPagePlan) hasExecutedEventsPKeyForwardScan() bool {
	if p.Relation == "events" && p.IndexName == "events_pkey" && p.ScanDir != "Backward" && p.Loops > 0 {
		return true
	}
	for _, child := range p.Plans {
		if child.hasExecutedEventsPKeyForwardScan() {
			return true
		}
	}
	return false
}

// A federation fold reads the project's history plus moved issues' history
// from other projects. The plan may scan a small event table a few times. A plan
// that searches the table again for each row of the project visits many times
// more event rows.
func TestFederationFoldEventsBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	// Keep autoanalyze from racing the explicit before/after statistics checks.
	_, err := store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)
	hub, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	others := make([]db.Project, 3)
	for i := range others {
		others[i], err = store.CreateProject(ctx, fmt.Sprintf("other-project-%d", i))
		require.NoError(t, err)
	}
	create := func(p db.Project, comments int) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "work", Author: "tester"})
		require.NoError(t, err)
		for range comments {
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "note", Author: "tester"})
			require.NoError(t, err)
		}
		return issue
	}
	move := func(issue db.Issue, from, to db.Project) {
		current, err := store.IssueByID(ctx, issue.ID)
		require.NoError(t, err)
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: current.Revision, Actor: "tester", Single: true})
		require.NoError(t, err)
	}
	create(hub, 1)
	// Moves out of the hub, into the hub, and between unrelated projects.
	for range 2 {
		move(create(hub, 1), hub, others[0])
		move(create(others[0], 1), others[0], hub)
		move(create(others[1], 1), others[1], others[2])
	}
	// History that the fold skips, written directly because only its size matters.
	_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 SELECT lpad(x::text,26,'0'),$1,$2,$3,'01U' || lpad((x/10)::text,23,'0'),'issue.updated','tester','{}',x,0,$4,'2026-05-23T12:00:00.000Z'
 FROM generate_series(1,200) n(x)`, store.InstanceUID(), others[1].ID, others[1].Name, strings.Repeat("d", 64))
	require.NoError(t, err)
	var total float64
	require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM events`).Scan(&total))

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err = store.ExecContext(ctx, `ANALYZE`)
			require.NoError(t, err)
		}
		for _, types := range [][]string{nil, db.FederationLinkAffectingEventTypes()} {
			t.Run(fmt.Sprintf("analyzed=%t/types=%d", analyzed, len(types)), func(t *testing.T) {
				query, args := pgstore.FederationFoldEventsQueryForTest(hub.ID, types)
				var raw []byte
				require.NoError(t, store.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+query, args...).Scan(&raw))
				var plans []struct{ Plan federationPagePlan }
				require.NoError(t, json.Unmarshal(raw, &plans))
				visited := plans[0].Plan.visitedEvents()
				t.Logf("%.0f event rows visited of %.0f", visited, total)
				require.LessOrEqual(t, visited, 3*total, "the fold must not search event history again for each row")
			})
		}
	}
}

func TestReadFederationBulkMovePageBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	for _, interleaved := range []bool{false, true} {
		t.Run(fmt.Sprintf("interleaved=%t", interleaved), func(t *testing.T) {
			store, _ := openConformanceStore(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			project, after := dbtest.SeedFederatedReadBulkHistory(t, store, interleaved)
			tx, err := store.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			var visited float64
			events, err := db.ReadFederationEventPage(t.Context(), tx, project, "", after, 1, true, explainedEventPage(t, tx, &visited))
			require.NoError(t, err)
			require.Len(t, events, 1)
			stride := int64(1)
			if interleaved {
				stride = 2
			}
			require.Equal(t, after+stride, events[0].ID)
			t.Logf("%.0f event rows visited", visited)
			require.LessOrEqual(t, visited, float64(16), "bulk histories must cost a small multiple of the page size")
		})
	}
}

// A scoped federation fold must drive from idx_events_issue_uid_id and never
// sequentially scan events from unrelated projects, with or without ANALYZE.
func TestPGFederationFoldScopedUnrelatedProjectBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err := store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)

	project, err := store.CreateProject(ctx, "scoped-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "target", Author: "tester"})
	require.NoError(t, err)
	unrelated, err := store.CreateProject(ctx, "unrelated-project")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 SELECT lpad(x::text,26,'0'),$1,$2,'unrelated-project','01U' || lpad(x::text,23,'0'),'issue.updated','tester',
 json_build_object('issue_uid','01U' || lpad(x::text,23,'0'),'title','noise')::text,x,0,$3,'2026-05-23T12:00:00.000Z'
 FROM generate_series(1,500) n(x)`, store.InstanceUID(), unrelated.ID, strings.Repeat("d", 64))
	require.NoError(t, err)

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err = store.ExecContext(ctx, `ANALYZE`)
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			query, args := pgstore.FederationFoldEventsScopedQueryForTest(project.ID, nil, []string{issue.UID})
			var raw []byte
			require.NoError(t, store.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+query, args...).Scan(&raw))
			var plans []struct{ Plan federationPagePlan }
			require.NoError(t, json.Unmarshal(raw, &plans))
			visited := plans[0].Plan.visitedEvents()
			t.Logf("500 unrelated events: %.0f event rows visited", visited)
			require.False(t, plans[0].Plan.hasSeqScanOnEvents(), "scoped fold must not Seq Scan events")
			require.LessOrEqual(t, visited, float64(100), "scoped fold must skip unrelated project events")
		})
	}
}

// Folding a single moved issue must not scan the retained history rows
// of unrelated moved issues in the former project.
func TestPGFederationFoldScopedMovedHistoryBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err := store.ExecContext(ctx, `ALTER TABLE events SET (autovacuum_enabled=false)`)
	require.NoError(t, err)

	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	dest, err := store.CreateProject(ctx, "dest-project")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO issues(uid,short_id,project_id,title,author,created_at,updated_at)
 SELECT lpad(x::text,26,'0'),lpad(x::text,8,'0'),$1,'Moved issue','tester','2026-05-23T12:00:00.000Z','2026-05-23T12:00:00.000Z'
 FROM generate_series(1,100) n(x)`, dest.ID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 SELECT lpad(x::text,26,'0'),$1,$2,'source-project',lpad((1+(x-1)%100)::text,26,'0'),'issue.updated','tester',
 json_build_object('issue_uid',lpad((1+(x-1)%100)::text,26,'0'),'title','Retained work')::text,x,0,$3,'2026-05-23T12:00:00.000Z'
 FROM generate_series(1,500) n(x)`, store.InstanceUID(), source.ID, strings.Repeat("a", 64))
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at)
 SELECT lpad((x+500)::text,26,'0'),$1,$2,'dest-project',lpad(x::text,26,'0'),'issue.moved','tester',
 json_build_object('issue_uid',lpad(x::text,26,'0'),'from_project_uid',$3::text,'from_short_id',lpad(x::text,8,'0'),'to_project_uid',$4::text,'to_short_id',lpad(x::text,8,'0'),'updated_at','2026-05-23T12:00:00.000Z')::text,x+500,0,$5,'2026-05-23T12:00:00.000Z'
 FROM generate_series(1,100) n(x)`, store.InstanceUID(), dest.ID, source.UID, dest.UID, strings.Repeat("b", 64))
	require.NoError(t, err)

	const subject = "00000000000000000000000001"
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err = store.ExecContext(ctx, `ANALYZE`)
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			query, args := pgstore.FederationFoldEventsScopedQueryForTest(dest.ID, nil, []string{subject})
			var raw []byte
			require.NoError(t, store.QueryRowContext(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+query, args...).Scan(&raw))
			var plans []struct{ Plan federationPagePlan }
			require.NoError(t, json.Unmarshal(raw, &plans))
			visited := plans[0].Plan.visitedEvents()
			t.Logf("500 former history / 100 moves: %.0f event rows visited", visited)
			require.False(t, plans[0].Plan.hasSeqScanOnEvents(), "scoped moved fold must not Seq Scan events")
			// Dest has 100 events (project.% leg scans idx_events_project) plus
			// ~6 rows for subject; the 500 source-project rows must be skipped.
			require.LessOrEqual(t, visited, float64(200), "scoped fold must skip unrelated former-project history")
		})
	}
}
