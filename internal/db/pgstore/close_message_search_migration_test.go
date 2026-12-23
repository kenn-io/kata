package pgstore_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

// Contract: schema 68 upgrades to 69 by indexing the close messages already in
// the event log, whatever their size.
func TestCloseMessageSearchMigrationUpgradesVersion68(t *testing.T) {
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
	stampSchemaVersion(ctx, t, admin, cfg.Schema, "68")
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Upgrade", Author: "tester"})
	require.NoError(t, err)
	// Without a prefix, or with one of 200,000 characters, these distinct
	// hyphenated words exceed the 1 MiB tsvector limit.
	var message strings.Builder
	message.WriteString("formatter " + strings.Repeat(" ", 99986) + "bluebird")
	for n := range 600 {
		message.WriteString(" " + strings.Repeat(string(rune(0x4e00+n)), 200) + "-" + strings.Repeat(string(rune(0x5e00+n)), 200))
	}
	message.WriteString(" suffix 修复登录页面")
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "wontfix", "tester", message.String(), nil)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "blue"})
	require.NoError(t, err)
	require.Empty(t, hits)
	hits, err = upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "formatter bluebird suffix 登录"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, issue.UID, hits[0].Issue.UID)
	require.Equal(t, []string{"close_message"}, hits[0].MatchedIn)
}
