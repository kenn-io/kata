package sqlitestore

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func seedPurgeProjectWithEvents(t testing.TB, quietIssues, busyEvents int) (*Store, db.Project) {
	t.Helper()
	d := openCostStore(t)
	ctx := t.Context()
	project, err := d.CreateProject(ctx, "purge-project")
	require.NoError(t, err)
	busyIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Busy issue", Author: "tester"})
	require.NoError(t, err)
	seedProjectUpdateEvents(t, d, project, busyIssue, busyEvents)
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
