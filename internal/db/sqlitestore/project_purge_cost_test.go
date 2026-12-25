package sqlitestore

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func seedPurgeProjectWithEvents(t testing.TB, quietIssues, busyEvents int) (*Store, db.Project) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	ctx := t.Context()
	project, err := d.CreateProject(ctx, "purge-project")
	require.NoError(t, err)
	busyIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Busy issue", Author: "tester"})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x),?,?,'purge-project',?,?,'issue.updated','tester',json_object('title',printf('Update %d',x)),1,0,? FROM n`,
		busyEvents, d.InstanceUID(), project.ID, busyIssue.ID, busyIssue.UID, strings.Repeat("a", 64))
	require.NoError(t, err)
	for i := range quietIssues {
		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("Quiet issue %d", i), Author: "tester"})
		require.NoError(t, err)
	}
	return d, project
}

// insertProjectIssuePurgeLogs records per-issue event counts and ID bounds;
// it must look up each issue's events by issue_id/related_issue_id instead of
// rescanning every event in the project once per issue.
func TestInsertProjectIssuePurgeLogs_PageBudget(t *testing.T) {
	ctx := t.Context()
	for _, analyzed := range []bool{false, true} {
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			d, project := seedPurgeProjectWithEvents(t, 50, 1_500)
			conn := pageCountingConn(t, d)
			if analyzed {
				_, err := conn.ExecContext(ctx, "ANALYZE")
				require.NoError(t, err)
			}
			_, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
			require.NoError(t, err)
			defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

			cronPullPageFetches(t, conn, true)
			require.NoError(t, insertProjectIssuePurgeLogs(ctx, conn, project, "tester", nil, d.InstanceUID()))
			pages := cronPullPageFetches(t, conn, false)
			t.Logf("51 issues, 1.5k events on one issue: %d page fetches", pages)
			require.LessOrEqual(t, pages, 3_000, "purge issue log query must not rescan all project events per issue")
		})
	}
}
