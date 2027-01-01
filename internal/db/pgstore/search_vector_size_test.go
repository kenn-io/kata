package pgstore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// Contract: schema 75 upgrades to 76 without rebuilding search data. The stored
// data equals what the new function returns, and a text that was refused before
// can be saved.
func TestSearchVectorSizeMigrationUpgradesVersion75(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "search_vector_size_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, config.Schema, "75")
	save := func(body string) error {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "links", Body: body, Author: "tester"})
		return err
	}
	require.NoError(t, save("see https://example.com/docs/café.html"))
	require.NoError(t, save(dbtest.LinkList(10_000)))
	require.ErrorContains(t, save(dbtest.LinkList(10_500)), "54000")
	require.NoError(t, store.Close())

	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	var same, total int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE s.tsv = kata_search_vector(i.title || ' ' || i.body)), count(*)
 FROM issues i JOIN issues_search s ON s.issue_id = i.id WHERE i.title = 'links'`).Scan(&same, &total))
	require.Equal(t, 2, total)
	require.Equal(t, 2, same)
	require.NoError(t, save(dbtest.LinkList(10_500)))
}

// The indexed beginning must fit whatever the text contains. The C locale
// treats every non-ASCII character as a letter, including the two that
// unaccent makes longest: "1/10" with a leading space and "rad/s". Hyphenated
// words store them twice.
func TestSearchVectorFitsDensestText(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.OpenWithConfig(ctx, createDatabase(t, dsn, "ENCODING 'UTF8' LOCALE 'C'"),
		pgstore.Config{Schema: "densest_text", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	var text strings.Builder
	text.WriteString("checkout ")
	letters := strings.NewReplacer("0", "⅒", "1", "㎮")
	for i := range 600 {
		text.WriteString(letters.Replace(fmt.Sprintf("%0200b-%0200b ", 2*i, 2*i+1)))
	}
	create := func(title, body string) db.Issue {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: body, Author: "tester"})
		require.NoError(t, err)
		return issue
	}
	create("body", text.String())
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: create("comments", "").ID, Body: text.String(), Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, create("close_message", "").ID, "wontfix", "tester", text.String(), nil)
	require.NoError(t, err)

	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "checkout"})
	require.NoError(t, err)
	require.Len(t, hits, 3)
	for _, hit := range hits {
		require.Equal(t, []string{hit.Issue.Title}, hit.MatchedIn)
	}
	// The fixture must stay near the limit of 1,048,575 bytes to prove anything.
	var size int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT pg_column_size(kata_search_vector(body)) FROM issues WHERE title = 'body'`).Scan(&size))
	require.Greater(t, size, 950_000)
}
