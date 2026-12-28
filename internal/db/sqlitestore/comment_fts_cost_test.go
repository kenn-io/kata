package sqlitestore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"modernc.org/sqlite"
)

func seedSearchFTSCommonWord(t testing.TB, issues int) (*sqlitestore.Store, *sql.DB, db.Project) {
	t.Helper()
	d, path := openTestDBWithPath(t)
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	_, err = raw.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO issues(uid,project_id,short_id,title,author)
 SELECT printf('%026d',x),?,printf('%08d',x),'common','tester' FROM n`, issues, p.ID)
	require.NoError(t, err)
	return &sqlitestore.Store{DB: raw}, raw, p
}

func TestSearchFTS_CommonWordPageBudget(t *testing.T) {
	store, raw, p := seedSearchFTSCommonWord(t, 2_000)
	ctx := t.Context()
	for name, search := range map[string]func(context.Context, db.SearchFTSParams) ([]db.SearchCandidate, error){
		"all": store.SearchFTS, "any": store.SearchFTSAny,
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := raw.Conn(ctx)
			require.NoError(t, err)
			sqlitePageFetches(t, conn, true)
			require.NoError(t, conn.Close())
			start := time.Now()
			hits, err := search(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: "common", Limit: 20})
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Len(t, hits, 20)
			for n, hit := range hits {
				require.Equal(t, int64(n+1), hit.Issue.ID)
				require.Equal(t, []string{"title"}, hit.MatchedIn)
			}
			conn, err = raw.Conn(ctx)
			require.NoError(t, err)
			count := sqlitePageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			t.Logf("2k issues / common / limit 20: %d page fetches, %.3f ms", count, float64(elapsed)/float64(time.Millisecond))
			// Eligibility reads each matching issue. Leave 500 fetches beyond
			// those 4k reads for the indexes and the 20 result projections.
			require.LessOrEqual(t, count, 4_500, "only the requested page needs issue and project projections")
		})
	}
}

func BenchmarkSearchFTS_CommonWord(b *testing.B) {
	store, _, p := seedSearchFTSCommonWord(b, 20_000)
	ctx := b.Context()
	for name, search := range map[string]func(context.Context, db.SearchFTSParams) ([]db.SearchCandidate, error){
		"all": store.SearchFTS, "any": store.SearchFTSAny,
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				hits, err := search(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: "common", Limit: 20})
				require.NoError(b, err)
				require.Len(b, hits, 20)
			}
		})
	}
}

func seedSearchFTSPageBudget(t testing.TB, issues, comments int, sparse, otherProject, interleaved bool) (*sqlitestore.Store, *sql.DB, db.Project) {
	t.Helper()
	d, path := openTestDBWithPath(t)
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue := createTesterIssueWithBody(ctx, t, d, p.ID, "login browser", "safari timeout")
	commentProject := p.ID
	if otherProject {
		other, err := d.CreateProject(ctx, "other-project")
		require.NoError(t, err)
		commentProject = other.ID
	}
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(1)
	tx, err := raw.BeginTx(ctx, nil)
	require.NoError(t, err)
	// Many issues also catch queries that probe every issue for absent words.
	_, err = tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO issues(uid,project_id,short_id,title,author) SELECT printf('%026d',x),?,printf('%08d',x),'ordinary task','tester' FROM n`, issues, commentProject)
	require.NoError(t, err)
	insertComment := prepareSeed(t, tx, `INSERT INTO comments(uid,issue_id,author,body) VALUES(?,?,'tester',?)`)
	commentSpread := int64(min(300, issues))
	for n := range comments {
		body := "login browser safari timeout"
		id := issue.ID + 1 + int64(n)%commentSpread
		if sparse {
			body = "ordinary text"
			if n == 0 {
				body = "needle"
			}
		}
		if interleaved && (n == 0 || n == comments-1) {
			id = issue.ID
		}
		_, err = insertComment.ExecContext(ctx, fmt.Sprintf("%026d", n+1), id, body)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	return &sqlitestore.Store{DB: raw}, raw, p
}

type searchFTSCostCase struct {
	name                              string
	testComments, benchComments       int
	sparse, otherProject, interleaved bool
	query                             string
	want, budget                      int
}

var searchFTSCostCases = []searchFTSCostCase{
	{"sparse same-project", 4_000, 100_000, true, false, false, "needle", 1, 96},
	{"dense other-project", 2_000, 30_000, false, true, false, "login", 1, 350},
	{"interleaved", 2_000, 30_000, false, true, true, "login browser safari timeout", 1, 1_600},
	{"absent word", 0, 0, false, false, false, "absentword", 0, 64},
}

func TestSearchFTS_PageBudget(t *testing.T) {
	for _, tc := range searchFTSCostCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, raw, p := seedSearchFTSPageBudget(t, 1_000, tc.testComments, tc.sparse, tc.otherProject, tc.interleaved)
			conn, err := raw.Conn(ctx)
			require.NoError(t, err)
			sqlitePageFetches(t, conn, true)
			require.NoError(t, conn.Close())
			start := time.Now()
			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: tc.query})
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Len(t, hits, tc.want)
			for _, hit := range hits {
				require.Equal(t, p.ID, hit.Issue.ProjectID)
			}
			conn, err = raw.Conn(ctx)
			require.NoError(t, err)
			count := sqlitePageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			t.Logf("%d comments: %d page fetches, %.3f ms", tc.testComments, count, float64(elapsed)/float64(time.Millisecond))
			require.LessOrEqual(t, count, tc.budget, "search must follow matching postings")
		})
	}
}

func BenchmarkSearchFTS(b *testing.B) {
	for _, tc := range searchFTSCostCases {
		b.Run(strings.ReplaceAll(tc.name, " ", "_"), func(b *testing.B) {
			ctx := b.Context()
			store, _, p := seedSearchFTSPageBudget(b, 10_000, tc.benchComments, tc.sparse, tc.otherProject, tc.interleaved)
			b.ReportAllocs()
			for b.Loop() {
				hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: tc.query})
				require.NoError(b, err)
				require.Len(b, hits, tc.want)
			}
		})
	}
}

// Page fetches include reads performed inside triggers, unlike returned-row counts.
func TestCommentWritesReadFixedPagesAsIssueGrows(t *testing.T) {
	d, path := openTestDBWithPath(t)
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue := createTesterIssueWithBody(ctx, t, d, p.ID, "ordinary task", "details")
	// The store's write-queue wrapper doesn't expose the driver's DBStatus.
	raw, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer func() { _ = raw.Close() }()
	conn, err := raw.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	pages := func(reset bool) int { return sqlitePageFetches(t, conn, reset) }
	counts := make(map[string]int)
	for _, size := range []int{16, 256} {
		for n := range size {
			_, err = conn.ExecContext(ctx, `INSERT INTO comments(uid,issue_id,author,body) VALUES(?,?,?,?)`, fmt.Sprintf("%026d", size*1000+n), issue.ID, "tester", strings.Repeat("neutral text ", 170))
			require.NoError(t, err)
		}
		for _, op := range []struct {
			name, sql string
			args      []any
		}{
			{"insert", `INSERT INTO comments(uid,issue_id,author,body) VALUES(?,?,?,?)`, []any{fmt.Sprintf("%026d", size), issue.ID, "tester", "searchable note"}},
			{"edit", `UPDATE comments SET body='replacement note' WHERE uid=?`, []any{fmt.Sprintf("%026d", size)}},
			{"delete", `DELETE FROM comments WHERE uid=?`, []any{fmt.Sprintf("%026d", size)}},
			{"title", `UPDATE issues SET title='updated task' WHERE id=?`, []any{issue.ID}},
		} {
			pages(true)
			_, err = conn.ExecContext(ctx, op.sql, op.args...)
			require.NoError(t, err)
			count := pages(false)
			t.Logf("%d comments %s: %d page fetches", size, op.name, count)
			if size == 16 {
				counts[op.name] = count
			} else {
				require.LessOrEqual(t, count, counts[op.name]+32, op.name)
			}
		}
		_, err = conn.ExecContext(ctx, `DELETE FROM comments WHERE issue_id=?`, issue.ID)
		require.NoError(t, err)
	}
}

func sqlitePageFetches(t *testing.T, conn *sql.Conn, reset bool) int {
	t.Helper()
	total := 0
	require.NoError(t, conn.Raw(func(raw any) error {
		for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
			n, _, err := raw.(sqlite.DBStatus).Status(op, reset)
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	}))
	return total
}

func TestSearchFTS_UnrelatedClosePageBudget(t *testing.T) {
	ctx := t.Context()
	store, raw, project := seedSearchFTSPageBudget(t, 2_000, 0, false, true, false)
	_, err := raw.ExecContext(ctx, `INSERT INTO events
 (uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
 SELECT i.uid, i.uid, p.id, p.name, i.id, i.uid, 'issue.closed', 'tester',
        '{"message":"login browser"}', 1, 0, printf('%064d', i.id)
 FROM issues i JOIN projects p ON p.id=i.project_id WHERE p.id<>? ORDER BY i.id`, project.ID)
	require.NoError(t, err)
	conn, err := raw.Conn(ctx)
	require.NoError(t, err)
	sqlitePageFetches(t, conn, true)
	require.NoError(t, conn.Close())
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "login"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, []string{"title"}, hits[0].MatchedIn)
	conn, err = raw.Conn(ctx)
	require.NoError(t, err)
	count := sqlitePageFetches(t, conn, false)
	require.NoError(t, conn.Close())
	t.Logf("2k unrelated closes: %d page fetches", count)
	require.LessOrEqual(t, count, 350, "follow postings without scoring unrelated events")
}
