package sqlitestore

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func openCostStore(t testing.TB) *Store {
	t.Helper()
	d, err := Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return d
}

func seedProjectUpdateEvents(t testing.TB, d *Store, project db.Project, issue db.Issue, count int) {
	t.Helper()
	_, err := d.ExecContext(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x),?,?,?,?,?,'issue.updated','tester',json_object('title',printf('Update %d',x)),1,0,? FROM n`,
		count, d.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID, strings.Repeat("a", 64))
	require.NoError(t, err)
}

func seedMergeProjectsWithUnrelatedEvents(t testing.TB, sourceIssues, unrelatedEvents int) (*Store, db.Project, db.Project) {
	t.Helper()
	d := openCostStore(t)
	ctx := t.Context()
	source, err := d.CreateProject(ctx, "merge-source")
	require.NoError(t, err)
	target, err := d.CreateProject(ctx, "merge-target")
	require.NoError(t, err)
	targetIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "Target issue", Author: "tester"})
	require.NoError(t, err)
	seedProjectUpdateEvents(t, d, target, targetIssue, unrelatedEvents)
	for i := range sourceIssues {
		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: fmt.Sprintf("Source issue %d", i), Author: "tester"})
		require.NoError(t, err)
	}
	return d, source, target
}

// extendCollidingSourceShortIDs checks target-side move and reset short_id
// reservations for every source issue; that lookup must use the partial
// expression indexes instead of scanning unrelated target events per source issue.
func TestExtendCollidingSourceShortIDs_PageBudget(t *testing.T) {
	ctx := t.Context()
	measure := func(t *testing.T, unrelated int, analyzed bool) int {
		t.Helper()
		d, source, target := seedMergeProjectsWithUnrelatedEvents(t, 20, unrelated)
		conn := pageCountingConn(t, d)
		if analyzed {
			_, err := conn.ExecContext(ctx, "ANALYZE")
			require.NoError(t, err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()

		cronPullPageFetches(t, conn, true)
		_, err = extendCollidingSourceShortIDs(ctx, tx, source.ID, target.ID, target.UID)
		require.NoError(t, err)
		return cronPullPageFetches(t, conn, false)
	}
	for _, analyzed := range []bool{false, true} {
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			small := measure(t, 200, analyzed)
			large := measure(t, 2_000, analyzed)
			t.Logf("20 source issues: 200 events=%d pages, 2k events=%d pages", small, large)
			require.LessOrEqual(t, large, small+20, "merge short_id lookup must not grow as unrelated events grow")
		})
	}
}
