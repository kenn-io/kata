package pgstore_test

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestCloseMessageSearchMigrationUpgradesVersion62(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	cfg := pgstore.Config{Schema: "close_message_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	index := func() string {
		t.Helper()
		var definition string
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT coalesce(max(indexdef),'') FROM pg_indexes
 WHERE schemaname=$1 AND indexname='idx_events_close_message_search'`, cfg.Schema).Scan(&definition))
		return definition
	}
	fresh := index()
	require.Contains(t, fresh, "USING gin")
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "62")
	require.Empty(t, index())
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	// A valid schema-62 close can exceed the size of a single tsvector.
	var message strings.Builder
	for n := range 100_000 {
		message.WriteString("word" + strconv.Itoa(n) + " ")
	}
	message.WriteString("formatter")
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "wontfix", "tester", message.String(), nil)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, index())
	hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "formatter"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, issue.UID, hits[0].Issue.UID)
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
}
