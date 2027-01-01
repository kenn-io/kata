package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: schema 74 upgrades to 75 in place by building the status history
// index, matching a fresh install, and closes made before the upgrade are found.
func TestIssueStatusIndexUpgradeVersion74InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	before, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = before.Close() })
	project, err := before.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, created, err := before.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Closed before the upgrade", Author: "worker"})
	require.NoError(t, err)
	_, closed, _, err := before.CloseIssue(ctx, issue.ID, "done", "worker", "closed before the upgrade", nil)
	require.NoError(t, err)
	definition := func(store *sqlitestore.Store) string {
		t.Helper()
		var sql string
		require.NoError(t, store.QueryRowContext(ctx, `SELECT COALESCE(max(sql),'') FROM sqlite_master WHERE type='index' AND name='idx_events_issue_status'`).Scan(&sql))
		return sql
	}
	fresh := definition(before)
	require.NotEmpty(t, fresh)
	stampSchemaVersion(ctx, t, before, 74)
	require.Empty(t, definition(before))
	require.NoError(t, before.Close())

	require.True(t, sqlitestore.UpgradesInPlace(74))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	after, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = after.Close() })
	version, err := after.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definition(after), "migrated and fresh schemas must agree")
	events, err := after.EventsAfter(ctx, db.EventsAfterParams{IssueUID: issue.UID, StatusHistory: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, []string{created.UID, closed.UID}, []string{events[0].UID, events[1].UID})
}
