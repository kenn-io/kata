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

// Contract: schema 76 upgrades to 77 without rebuilding search data. The stored
// data equals what the new function returns, and a text that was refused before
// can be saved.
func TestSearchVectorSizeMigrationUpgradesVersion76(t *testing.T) {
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
	stampSchemaVersion(ctx, t, admin, config.Schema, "76")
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

// PostgreSQL indexes a hyphenated word inside a path whole, in parts, and once
// more when Kata separates the words, so even 100,000 characters can exceed its
// limit. The save must succeed and keep the words searchable.
func TestSearchVectorSavesDenseText(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	var text strings.Builder
	text.WriteString("checkout ")
	letters := strings.NewReplacer("0", "𐐨", "1", "𐐩")
	for i := range 400 {
		text.WriteString("./a" + letters.Replace(fmt.Sprintf("%0350b", i)) + "-x ")
	}
	create := func(title, body string) db.Issue {
		t.Helper()
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: body, Author: "tester"})
		require.NoError(t, err)
		return issue
	}
	save := func(title string) {
		t.Helper()
		create(title, text.String())
		_, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: create("comments", "").ID, Body: text.String(), Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, create("close_message", "").ID, "wontfix", "tester", text.String(), nil)
		require.NoError(t, err)
	}
	save("body")
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "checkout"})
	require.NoError(t, err)
	require.Len(t, hits, 3)
	for _, hit := range hits {
		require.Equal(t, []string{hit.Issue.Title}, hit.MatchedIn)
	}

	// Kata's own rules can't reach the last resort, but a server's unaccent
	// rules are its own. Stand in for rules that expand the text too far.
	_, err = store.ExecContext(ctx, `CREATE OR REPLACE FUNCTION kata_search_text(value text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
 SELECT value || ' ' || string_agg(md5(n::text), ' ') FROM generate_series(1, 40000) n $$`)
	require.NoError(t, err)
	save("unindexed")
	var words int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT length(s.tsv) FROM issues_search s JOIN issues i ON i.id = s.issue_id WHERE i.title = 'unindexed'`).Scan(&words))
	require.Zero(t, words)
}

// The cut keeps a word that ends at character 100,000 and drops one that goes on.
func TestSearchVectorCutKeepsWholeWords(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "links", Author: "tester"})
	require.NoError(t, err)
	start := strings.Repeat(" ", 99_996)
	for _, body := range []string{start + "blue " + dbtest.LinkList(10_500), start + "bird" + "cage " + dbtest.LinkList(10_500)} {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: body, Author: "tester"})
		require.NoError(t, err)
	}
	for query, want := range map[string]int{"blue": 1, "bird": 0} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, want, query)
	}

	search := func(query string, want []string) {
		t.Helper()
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, want, hits[0].MatchedIn)
	}
	// The cut of a long body must not report a word that the body doesn't hold.
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "hawk", Body: start + "hawkweed", Author: "tester"})
	require.NoError(t, err)
	search("hawk", []string{"title"})
	// The title pushes the body's word past the cut, so only the comment matches.
	pushed, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "pushes it out", Body: start + "wren " + dbtest.LinkList(10_500), Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: pushed.ID, Body: "a wren", Author: "tester"})
	require.NoError(t, err)
	search("wren", []string{"comments"})
}

// A body can fit the limit alone but not together with its title. The stored data
// then holds separated words where the body's own data holds whole links.
func TestSearchFindsLinkPartsWhenTitleExceedsLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Investigate broken links", Body: dbtest.LinkList(10_077), Author: "tester"})
	require.NoError(t, err)
	var stored, alone bool
	require.NoError(t, store.QueryRowContext(ctx, `SELECT s.tsv @@ 'reference'::tsquery, kata_search_vector(i.body) @@ 'reference'::tsquery
 FROM issues i JOIN issues_search s ON s.issue_id = i.id`).Scan(&stored, &alone))
	require.True(t, stored)
	require.False(t, alone, "the body alone must be indexed by whole links")
	for _, query := range []string{"reference", "reference/00001"} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		require.Equal(t, []string{"body"}, hits[0].MatchedIn, query)
	}

	// A body stored by its whole links doesn't match their parts, so only the
	// comment does.
	whole, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "links", Body: dbtest.LinkList(10_000), Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: whole.ID, Body: "see reference/00001", Author: "tester"})
	require.NoError(t, err)
	for _, query := range []string{"reference", "reference/00001"} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		got := map[string][]string{}
		for _, hit := range hits {
			got[hit.Issue.Title] = hit.MatchedIn
		}
		require.Equal(t, map[string][]string{"Investigate broken links": {"body"}, "links": {"comments"}}, got, query)
	}
}
