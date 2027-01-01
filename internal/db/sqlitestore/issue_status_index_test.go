package sqlitestore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// The status history read must find its rows through the partial index, before
// and after ANALYZE, rather than walk every event of a heavily edited issue.
func TestIssueStatusHistoryUsesPartialIndex(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared table", Author: "worker"})
	require.NoError(t, err)
	query, args := eventsAfterQuery(ctx, db.EventsAfterParams{IssueUID: issue.UID, StatusHistory: true, Limit: 1000})
	const want = "SEARCH e USING INDEX idx_events_issue_status (issue_uid=? AND id>?)"
	require.Contains(t, explainQueryPlan(t, store, query, args...), want)
	_, err = store.ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)
	require.Contains(t, explainQueryPlan(t, store, query, args...), want)
}
