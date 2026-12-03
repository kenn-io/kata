package sqlitestore

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Bulk moves must not make folding each retained event scan every move. Page
// fetches count the work even when SQLite serves the entire history from cache.
func TestFederationFoldBulkMovePageBudget(t *testing.T) {
	d, project := seedFederationFoldMoves(t, 2_000, 200)
	conn := pageCountingConn(t, d)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			// Each subtest closes its read transaction before statistics change.
			_, err := conn.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			events, err := federationFoldEventsScoped(t.Context(), tx, project.ID, nil, nil)
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			var retained int
			require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT count(*) FROM events WHERE project_id=?", project.ID).Scan(&retained))
			require.Len(t, events, retained+2_000)
			t.Logf("2k history / 200 moves: %d page fetches", pages)
			require.LessOrEqual(t, pages, 12_000, "bulk moves must not multiply history reads by move count")
		})
	}
}

func BenchmarkFederationFoldBulkMoves(b *testing.B) {
	for _, moves := range []int{0, 3_400} {
		for _, group := range []bool{false, true} {
			b.Run(fmt.Sprintf("history=221000/moves=%d/group=%t", moves, group), func(b *testing.B) {
				d, project := seedFederationFoldMoves(b, 221_000, moves)
				projectIDs := []int64{project.ID}
				if group {
					var sourceID int64
					require.NoError(b, d.QueryRowContext(b.Context(), "SELECT id FROM projects WHERE name='source-project'").Scan(&sourceID))
					projectIDs = append(projectIDs, sourceID)
					for i := range 23 {
						p, err := d.CreateProject(b.Context(), fmt.Sprintf("group-project-%d", i))
						require.NoError(b, err)
						projectIDs = append(projectIDs, p.ID)
						_, err = d.ExecContext(b.Context(), `UPDATE events SET project_id=$1, project_name=$2 WHERE project_id=$3 AND id % 25=$4`, p.ID, p.Name, sourceID, i)
						require.NoError(b, err)
					}
				}
				tx, err := d.BeginTx(b.Context(), nil)
				require.NoError(b, err)
				defer func() { require.NoError(b, tx.Rollback()) }()
				b.ReportAllocs()
				for b.Loop() {
					if group {
						_, err = federationGroupFoldProjection(b.Context(), tx, projectIDs)
					} else {
						_, err = federationFoldEventsScoped(b.Context(), tx, project.ID, nil, nil)
					}
					require.NoError(b, err)
				}
			})
		}
	}
}

// Seed already-materialized destination identities and retained source events,
// avoiding the unrelated cost of creating and replaying thousands of issues.
func seedFederationFoldMoves(t testing.TB, history, moves int) (*Store, db.Project) {
	t.Helper()
	d, destination, _ := incrementalTestStore(t)
	source, err := d.CreateProject(t.Context(), "source-project")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
 INSERT INTO issues(uid,short_id,project_id,title,author)
 SELECT printf('%026d',x),printf('%08d',x),$2,'Moved issue','tester' FROM n`, max(moves, 1), destination.ID)
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x),$2,$3,'source-project',printf('%026d',1+(x-1)%$4),'issue.updated','tester',
 json_object('issue_uid',printf('%026d',1+(x-1)%$4),'title','Retained work'),x,0,$5 FROM n`, history, d.InstanceUID(), source.ID, max(moves, 1), strings.Repeat("a", 64))
	require.NoError(t, err)
	if moves == 0 {
		return d, destination
	}
	_, err = d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x+$2),$3,$4,'hub-project',printf('%026d',x),'issue.moved','tester',
 json_object('issue_uid',printf('%026d',x),'from_project_uid',$5,'from_short_id',printf('%08d',x),'to_project_uid',$6,'to_short_id',printf('%08d',x),'updated_at','2026-05-23T12:00:00.000Z'),x+$2,0,$7 FROM n`, moves, history, d.InstanceUID(), destination.ID, source.UID, destination.UID, strings.Repeat("b", 64))
	require.NoError(t, err)
	return d, destination
}

// pageCountingConn opens one dedicated connection to the store's database so
// cronPullPageFetches counts only the pages read by queries on it.
func pageCountingConn(t *testing.T, d *Store) *sql.Conn {
	t.Helper()
	raw, err := sql.Open("sqlite", d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	conn, err := raw.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return conn
}

func TestFederationFoldScopedPageBudget(t *testing.T) {
	d, project := seedFederationFoldMoves(t, 2_000, 200)
	conn := pageCountingConn(t, d)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := conn.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			events, err := federationFoldEventsForIssues(t.Context(), tx, project.ID, []string{"00000000000000000000000001"})
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			var ids []string
			for _, event := range events {
				if strings.HasPrefix(event.UID, "000000000000000000000") {
					ids = append(ids, strings.TrimLeft(event.UID, "0"))
				}
			}
			require.Equal(t, []string{"1", "201", "401", "601", "801", "1001", "1201", "1401", "1601", "1801", "2001"}, ids)
			t.Logf("%d page fetches", pages)
			require.LessOrEqual(t, pages, 250)
		})
	}
}

func TestFederationFoldSelection(t *testing.T) {
	d, project := seedFederationFoldMoves(t, 4, 2)
	const one = "00000000000000000000000001"
	var sourceID int64
	require.NoError(t, d.QueryRowContext(t.Context(), `SELECT id FROM projects WHERE name='source-project'`).Scan(&sourceID))
	for _, row := range []struct {
		id      int
		project int64
		issue   any
	}{{7, project.ID, one}, {8, sourceID, nil}} {
		_, err := d.ExecContext(t.Context(), `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash) VALUES(printf('%026d',?),?,?,'test-project',?,'cron.observed','tester',json_object('issue_uid',?),?,0,?)`, row.id, d.InstanceUID(), row.project, row.issue, one, row.id, strings.Repeat("c", 64))
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name         string
		types, scope []string
		want         []string
		projectEvent bool
	}{
		{"all", nil, nil, []string{"1", "2", "3", "4", "5", "6", "7"}, false},
		{"typed", []string{"issue.updated"}, nil, []string{"1", "2", "3", "4"}, false},
		{"scoped", nil, []string{one}, []string{"1", "3", "5", "7"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := d.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			events, err := federationFoldEventsScoped(t.Context(), tx, project.ID, tc.types, tc.scope)
			require.NoError(t, err)
			var ids []string
			var projectEvent bool
			for _, event := range events {
				if strings.HasPrefix(event.Type, "project.") {
					projectEvent = true
				}
				if strings.HasPrefix(event.UID, "0000000000000000000000000") {
					ids = append(ids, strings.TrimLeft(event.UID, "0"))
				}
			}
			require.Equal(t, tc.want, ids)
			if tc.projectEvent {
				require.True(t, projectEvent)
			}
		})
	}
}

func TestFederationFoldScopedMovedHistoryPageBudget(t *testing.T) {
	d, project := seedFederationFoldMoves(t, 500, 500)
	const subject = "00000000000000000000000001"
	_, err := d.ExecContext(t.Context(), `UPDATE events SET issue_uid=?,payload=json_set(payload,'$.issue_uid',?) WHERE type='issue.updated'`, subject, subject)
	require.NoError(t, err)
	conn := pageCountingConn(t, d)
	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	cronPullPageFetches(t, conn, true)
	events, err := federationFoldEventsForIssues(t.Context(), tx, project.ID, []string{subject})
	require.NoError(t, err)
	pages := cronPullPageFetches(t, conn, false)
	var ids []string
	for _, event := range events {
		if strings.HasPrefix(event.UID, "0000000000000000000000") {
			ids = append(ids, event.UID)
		}
	}
	require.Len(t, ids, 501)
	for i, id := range ids {
		require.Equal(t, fmt.Sprintf("%026d", i+1), id)
	}
	t.Logf("%d page fetches", pages)
	require.LessOrEqual(t, pages, 600)
}

func TestFederationFoldScopedQueryPlanAvoidsEventsTableScan(t *testing.T) {
	d, project := seedFederationFoldMoves(t, 400, 50)
	const subject = "00000000000000000000000001"
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := d.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			query, args := federationFoldEventsQuery(project.ID, nil, []string{subject})
			rows, err := d.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			t.Logf("plan:\n%s", plan)
			require.NotContains(t, plan, "SCAN e\n", "scoped fold must not full-scan events")
			require.NotContains(t, plan, "SCAN e USING", "scoped fold must seek e by issue_uid, not scan an index")
			require.NotContains(t, plan, "SCAN reset USING", "scoped fold must seek reset by issue_uid")
			require.NotContains(t, plan, "SCAN m USING", "scoped fold must not scan all moves")
			for _, line := range details {
				require.NotEqual(t, "SCAN e", line, "scoped fold must not full-scan events")
			}
		})
	}
}

func seedFederationFoldUnrelatedEvents(t testing.TB, unrelated int) (*Store, db.Project, db.Issue) {
	t.Helper()
	d, project, issue := incrementalTestStore(t)
	unrelatedProject, err := d.CreateProject(t.Context(), "unrelated-project")
	require.NoError(t, err)
	_, err = d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x),$2,$3,'unrelated-project',printf('01U%023d',x),'issue.updated','tester',
 json_object('issue_uid',printf('01U%023d',x),'title','noise'),x,0,$4 FROM n`, unrelated, d.InstanceUID(), unrelatedProject.ID, strings.Repeat("d", 64))
	require.NoError(t, err)
	return d, project, issue
}

func TestFederationFoldScopedUnrelatedProjectPageBudget(t *testing.T) {
	d, project, issue := seedFederationFoldUnrelatedEvents(t, 2_000)

	conn := pageCountingConn(t, d)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := conn.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			events, err := federationFoldEventsForIssues(t.Context(), tx, project.ID, []string{issue.UID})
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			require.NotEmpty(t, events)
			t.Logf("2k unrelated events: %d page fetches", pages)
			require.LessOrEqual(t, pages, 100, "scoped fold must ignore unrelated projects' events")
		})
	}
}

func BenchmarkFederationFoldScopedUnrelatedProject(b *testing.B) {
	d, project, issue := seedFederationFoldUnrelatedEvents(b, 15_000)
	_, err := d.ExecContext(b.Context(), "ANALYZE")
	require.NoError(b, err)
	tx, err := d.BeginTx(b.Context(), nil)
	require.NoError(b, err)
	defer func() { require.NoError(b, tx.Rollback()) }()
	b.ReportAllocs()
	for b.Loop() {
		events, err := federationFoldEventsForIssues(b.Context(), tx, project.ID, []string{issue.UID})
		require.NoError(b, err)
		require.NotEmpty(b, events)
	}
}

func TestFederationFoldScopedMatchesFullQuery(t *testing.T) {
	ctx := t.Context()
	d, dest, plain := incrementalTestStore(t)
	source, err := d.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	foreign, err := d.CreateProject(ctx, "foreign-project")
	require.NoError(t, err)

	// 1. Retained move: issue created in source, moved to dest.
	movedUID := "01M00000000000000000000001"
	// 2. Snapshot relocation without retained move, plus post-departure source snapshot (excluded).
	relocUID := "01R00000000000000000000001"
	// 3. Snapshot relocation out and back (return in (departure, laterSnapshot] -> included).
	roundTripUID := "01T00000000000000000000001"
	// 4. Foreign-only issue unrelated to dest (excluded from dest).
	foreignOnlyUID := "01F00000000000000000000001"

	insert := func(uid string, pid int64, pname string, issueUID *string, typ, payload string, hlc int64) {
		t.Helper()
		_, err := d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 VALUES(?,?,?,?,?,?,?,?,?,0,?)`, uid, d.InstanceUID(), pid, pname, issueUID, typ, "tester", payload, hlc, strings.Repeat("e", 64))
		require.NoError(t, err)
	}

	insert("01E00000000000000000000001", dest.ID, dest.Name, nil, "project.author_rewritten", `{"from":"old","to":"new"}`, 50)
	insert("01E00000000000000000000002", source.ID, source.Name, &movedUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"moved"}`, movedUID), 100)
	insert("01E00000000000000000000003", dest.ID, dest.Name, &movedUID, "issue.moved", fmt.Sprintf(`{"issue_uid":%q,"from_project_uid":%q,"to_project_uid":%q}`, movedUID, source.UID, dest.UID), 200)

	// Snapshot relocation: source -> dest at HLC 300; stale source snapshot at HLC 400 (must stay excluded).
	insert("01E00000000000000000000004", source.ID, source.Name, &relocUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"orig"}`, relocUID), 150)
	insert("01E00000000000000000000005", dest.ID, dest.Name, &relocUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"relocated"}`, relocUID), 300)
	insert("01E00000000000000000000006", source.ID, source.Name, &relocUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000005"}`, 301)
	insert("01E00000000000000000000007", source.ID, source.Name, &relocUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"stale-source-snap"}`, relocUID), 400)

	// Round trip: source -> dest at HLC 500, dest -> source at HLC 600, later source snapshot at HLC 700 (must be included!).
	insert("01E00000000000000000000008", source.ID, source.Name, &roundTripUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"rt-orig"}`, roundTripUID), 160)
	insert("01E00000000000000000000009", dest.ID, dest.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-dest"}`, roundTripUID), 500)
	insert("01E00000000000000000000010", source.ID, source.Name, &roundTripUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000009"}`, 501)
	insert("01E00000000000000000000011", source.ID, source.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-back"}`, roundTripUID), 600)
	insert("01E00000000000000000000012", dest.ID, dest.Name, &roundTripUID, "sync.reset_required", `{"move_event_uid":"01E00000000000000000000011"}`, 601)
	insert("01E00000000000000000000013", source.ID, source.Name, &roundTripUID, "issue.snapshot", fmt.Sprintf(`{"uid":%q,"title":"rt-after-return"}`, roundTripUID), 700)

	insert("01E00000000000000000000014", foreign.ID, foreign.Name, &foreignOnlyUID, "issue.created", fmt.Sprintf(`{"uid":%q,"title":"foreign"}`, foreignOnlyUID), 170)

	tx, err := d.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()

	full, err := federationFoldEvents(ctx, tx, dest.ID)
	require.NoError(t, err)

	filterFull := func(scope []string) []db.FoldEvent {
		allowed := make(map[string]bool, len(scope))
		for _, uid := range scope {
			allowed[uid] = true
		}
		var want []db.FoldEvent
		for _, ev := range full {
			if strings.HasPrefix(ev.Type, "project.") || allowed[ev.IssueUID] {
				want = append(want, ev)
			}
		}
		return want
	}

	largeScope := make([]string, 600)
	for i := range largeScope {
		largeScope[i] = fmt.Sprintf("01Z%023d", i)
	}
	largeScope[0], largeScope[599] = plain.UID, relocUID

	for _, tc := range []struct {
		name  string
		scope []string
	}{
		{"plain", []string{plain.UID}},
		{"moved", []string{movedUID}},
		{"relocated-excludes-post-departure-snapshot", []string{relocUID}},
		{"roundtrip-includes-post-return-snapshot", []string{roundTripUID}},
		{"foreign-only-excluded", []string{foreignOnlyUID}},
		{"mixed", []string{plain.UID, movedUID, relocUID, roundTripUID, foreignOnlyUID}},
		{"over-500-uids", largeScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := federationFoldEventsForIssues(ctx, tx, dest.ID, tc.scope)
			require.NoError(t, err)
			require.Equal(t, filterFull(tc.scope), got)
		})
	}
}

// Editing a previously moved issue must stay independent of its former
// project's history and do far less work than a full project rebuild.
func TestFederationMovedIssueEditWorkIndependentOfProjectHistory(t *testing.T) {
	t.Run("former-project-history", func(t *testing.T) {
		var fetches []int
		for _, count := range []int{100, 1_500} {
			d, source, moved := incrementalTestStore(t)
			ctx := t.Context()
			dest, err := d.CreateProject(ctx, "dest-project")
			require.NoError(t, err)
			_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
			require.NoError(t, err)
			_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: moved.ID, FromProjectID: source.ID, ToProjectID: dest.ID, IfMatchRev: moved.Revision, Actor: "tester",
			})
			require.NoError(t, err)

			seedCronPullHistory(t, d, source, count)
			_, err = d.ExecContext(ctx, "ANALYZE")
			require.NoError(t, err)

			editEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.updated",
				fmt.Sprintf(`{"issue_uid":%q,"title":"edited-after-move"}`, moved.UID), 9_000_001_000_000)

			raw, err := sql.Open("sqlite", d.Path()+"?_pragma=foreign_keys(1)")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			raw.SetMaxOpenConns(1)
			store := &Store{DB: raw, instanceUID: d.instanceUID}

			conn, err := raw.Conn(ctx)
			require.NoError(t, err)
			cronPullPageFetches(t, conn, true)
			require.NoError(t, conn.Close())

			res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID:        dest.ID,
				SpokeInstanceUID: editEv.OriginInstanceUID,
				EventFeatures:    db.IssueMoveEventFeature,
				Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: editEv}},
			})
			require.NoError(t, err)
			require.Equal(t, 1, res.Accepted)

			conn, err = raw.Conn(ctx)
			require.NoError(t, err)
			n := cronPullPageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			t.Logf("former_history=%d page_fetches=%d", count, n)
			fetches = append(fetches, n)

			got, err := d.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "edited-after-move", got.Title)
		}
		require.LessOrEqual(t, fetches[1], fetches[0]+150, "unrelated former-project history must not grow moved-issue edit apply work")
	})

	t.Run("target-project-vs-full-rebuild", func(t *testing.T) {
		d, source, moved := incrementalTestStore(t)
		ctx := t.Context()
		dest, err := d.CreateProject(ctx, "dest-project")
		require.NoError(t, err)
		_, err = d.EnableProjectFederation(ctx, dest.ID, "tester")
		require.NoError(t, err)
		_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: moved.ID, FromProjectID: source.ID, ToProjectID: dest.ID, IfMatchRev: moved.Revision, Actor: "tester",
		})
		require.NoError(t, err)
		seedCronPullHistory(t, d, dest, 1_500)
		_, err = d.ExecContext(ctx, "ANALYZE")
		require.NoError(t, err)

		editEv := incrementalRemoteEvent(t, dest, moved.UID, "issue.updated",
			fmt.Sprintf(`{"issue_uid":%q,"title":"edited-after-move"}`, moved.UID), 9_000_001_000_000)
		raw, err := sql.Open("sqlite", d.Path()+"?_pragma=foreign_keys(1)")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, raw.Close()) })
		raw.SetMaxOpenConns(1)
		store := &Store{DB: raw, instanceUID: d.instanceUID}

		measure := func(fn func() error) int {
			t.Helper()
			conn, err := raw.Conn(ctx)
			require.NoError(t, err)
			cronPullPageFetches(t, conn, true)
			require.NoError(t, conn.Close())
			require.NoError(t, fn())
			conn, err = raw.Conn(ctx)
			require.NoError(t, err)
			n := cronPullPageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			return n
		}

		scopedPages := measure(func() error {
			res, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID:        dest.ID,
				SpokeInstanceUID: editEv.OriginInstanceUID,
				EventFeatures:    db.IssueMoveEventFeature,
				Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: editEv}},
			})
			require.Equal(t, 1, res.Accepted)
			return err
		})
		fullPages := measure(func() error {
			return store.MaterializeFederatedProject(ctx, dest.ID)
		})
		t.Logf("target_history=1500 scoped_pages=%d full_rebuild_pages=%d", scopedPages, fullPages)
		require.Less(t, scopedPages*2, fullPages, "scoped edit on a previously moved issue must read far fewer pages than a full project rebuild")
	})
}
