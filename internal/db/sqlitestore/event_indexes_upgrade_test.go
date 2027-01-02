package sqlitestore_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: schema 79 upgrades to 80 in place by building the event window and
// project/type/id indexes, matching a fresh install, and pre-upgrade events are
// returned by DigestInWindow and typed EventsAfter queries.
func TestEventWindowAndTypeIndexesUpgradeVersion79InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	before, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = before.Close() })

	project, err := before.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := before.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Pre-upgrade event subject", Author: "worker",
	})
	require.NoError(t, err)
	_, _, _, err = before.CloseIssue(ctx, issue.ID, "done", "worker", "closed before upgrade", nil)
	require.NoError(t, err)
	_, reopened, _, err := before.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)

	indexDef := func(store *sqlitestore.Store, name string) string {
		t.Helper()
		var def string
		require.NoError(t, store.QueryRowContext(ctx, `SELECT COALESCE(max(sql),'') FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&def))
		return def
	}
	freshCreated := indexDef(before, "idx_events_project_created")
	freshTypeID := indexDef(before, "idx_events_project_type_id")
	require.NotEmpty(t, freshCreated)
	require.NotEmpty(t, freshTypeID)

	stampSchemaVersion(ctx, t, before, 79)
	require.Empty(t, indexDef(before, "idx_events_project_created"))
	require.Empty(t, indexDef(before, "idx_events_project_type_id"))
	require.NoError(t, before.Close())

	require.True(t, sqlitestore.UpgradesInPlace(79))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))

	after, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = after.Close() })

	version, err := after.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, freshCreated, indexDef(after, "idx_events_project_created"), "migrated and fresh schemas must agree")
	require.Equal(t, freshTypeID, indexDef(after, "idx_events_project_type_id"), "migrated and fresh schemas must agree")

	since := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.000Z")
	until := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000Z")
	digest, err := after.DigestInWindow(ctx, db.EventsInWindowParams{
		Since: since, Until: until, ProjectID: project.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, digest.Totals.Created)
	require.Equal(t, 1, digest.Totals.Closed)
	require.Equal(t, 1, digest.Totals.Reopened)

	events, err := after.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID:  project.ID,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.reopened"}},
		Limit:      10,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, reopened.UID, events[0].UID)
}
