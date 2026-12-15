package pgstore_test

import (
	"database/sql"
	"fmt"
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
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "62")
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	// Exceed the 1 MiB tsvector limit with distinct words under 2048 bytes.
	// Equal-width words put the midpoint inside "formatter" with no whitespace.
	const half = 400
	prefix := strings.Repeat("a", 1500)
	words := make([]string, 2*half+1)
	for n := range words {
		words[n] = fmt.Sprintf("%s%03d", prefix, n)
	}
	words[half] = "formatter"
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "wontfix", "tester", strings.Join(words, ","), nil)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	query := words[0] + " formatter " + words[len(words)-1]
	hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, issue.UID, hits[0].Issue.UID)
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
	for _, fragment := range []string{"form", "atter"} {
		hits, err = upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: fragment})
		require.NoError(t, err)
		require.Empty(t, hits, "unexpected match for %q", fragment)
	}
}
