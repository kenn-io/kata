package pgstore_test

import (
	"context"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestSearchFTSPastPositionLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	body := strings.Repeat("log ", 17_000) + "https://example.com/api/users alpha-beta session of the go"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "log", Body: body, Author: "tester"})
	require.NoError(t, err)
	for _, query := range []string{"https://example.com/api/users", "alpha-beta", "session_go"} {
		t.Run(query, func(t *testing.T) {
			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, issue.ID, hits[0].Issue.ID)
			require.Equal(t, []string{"body"}, hits[0].MatchedIn)
		})
	}
	t.Run("zero rank beats a newer close message", func(t *testing.T) {
		newer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "other", Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, newer.ID, "wontfix", "tester", "alpha-beta", nil)
		require.NoError(t, err)
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "alpha-beta", Limit: 1})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, issue.ID, hits[0].Issue.ID)
		require.Zero(t, hits[0].Score)
	})
}

func TestSearchFTSScopeFiltersAndTieBreak(t *testing.T) {
	if testing.Short() {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "root", Author: "example-author"})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "café login", Body: "session expired", Author: "example-author",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}, Labels: []string{"bug"},
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: child.ID, Body: "browser reset", Author: "example-author"})
	require.NoError(t, err)
	sibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "café login", Body: "session expired", Author: "example-author", Labels: []string{"bug"},
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: sibling.ID, Body: "browser reset", Author: "example-author"})
	require.NoError(t, err)
	for name, search := range map[string]func(context.Context, db.SearchFTSParams) ([]db.SearchCandidate, error){
		"all": store.SearchFTS, "any": store.SearchFTSAny,
	} {
		t.Run(name, func(t *testing.T) {
			for query, fields := range map[string][]string{
				"cafe": {"title"}, "session": {"body"}, "browser": {"comments"},
				"login session browser": {"title", "body", "comments"},
			} {
				if name == "any" {
					if query == "browser" {
						continue
					} else if query == "login session browser" {
						fields = []string{"title", "body"}
					}
				}
				hits, err := search(ctx, db.SearchFTSParams{
					ProjectID: project.ID, Query: query, Limit: 1, Status: "open", Labels: []string{"BUG"},
					IssueScope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID},
				})
				require.NoError(t, err)
				require.Len(t, hits, 1, "query %q must match the scoped child", query)
				require.Equal(t, child.UID, hits[0].Issue.UID)
				require.Equal(t, fields, hits[0].MatchedIn)
				require.Equal(t, child.Revision, hits[0].Issue.Revision)
			}
			hits, err := search(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "login", Limit: 1})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, sibling.UID, hits[0].Issue.UID, "equal-score candidates retain the descending ID tie-break before LIMIT")
			hits, err = search(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "login", Limit: 1, AllowedIssueIDs: []int64{child.ID}})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, child.UID, hits[0].Issue.UID)
			hits, err = search(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "login", Limit: 1, ExcludeLabels: []string{"BUG"}})
			require.NoError(t, err)
			require.Empty(t, hits)
		})
	}
}

func TestSearchFTS_PunctuationLexemes(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "login http://a.example/x'y", Body: "browser", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "timeout"})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, query string
		any         bool
		fields      []string
	}{
		{"all_across_documents", "login,browser,timeout", false, []string{"title", "body", "comments"}},
		{"any_lexeme", "login,absent", true, []string{"title"}},
		{"distinct_lexemes", "login,login timeout", false, []string{"title", "comments"}},
		{"literal_url_all", "http://a.example/x'y", false, []string{"title"}},
		{"literal_url_any", "http://a.example/x'y", true, []string{"title"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			search := store.SearchFTS
			if tc.any {
				search = store.SearchFTSAny
			}
			hits, err := search(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.query})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, issue.ID, hits[0].Issue.ID)
			require.Equal(t, tc.fields, hits[0].MatchedIn)
		})
	}
}

func TestSearchFTSAnyFindsReorderedPunctuatedWords(t *testing.T) {
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "alpha beta", Body: "gamma delta", Author: "tester"})
	require.NoError(t, err)
	for _, query := range []string{"beta-alpha delta-gamma", "beta/alpha", "delta.gamma"} {
		hits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		require.Equal(t, issue.ID, hits[0].Issue.ID)
	}
}

// countSearchTextReads makes the sequence search_text_reads count the search
// vectors built for texts that end with "counted".
func countSearchTextReads(t *testing.T, store *pgstore.Store) {
	t.Helper()
	_, err := store.ExecContext(t.Context(), `CREATE SEQUENCE search_text_reads;
CREATE OR REPLACE FUNCTION kata_search_text(value text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF value LIKE '%counted' THEN PERFORM nextval('search_text_reads'); END IF;
  RETURN value;
END $$`)
	require.NoError(t, err)
}

// Creating an issue looks for similar ones with every word of its text.
// Building the vector of a long body takes a large part of a second, so the
// number of words must not multiply it.
func TestSearchFTSAnyBuildsBodyVectorOnce(t *testing.T) {
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "links", Body: "only counted", Author: "tester"})
	require.NoError(t, err)
	countSearchTextReads(t, store)
	hits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "broken links on the page"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, []string{"title"}, hits[0].MatchedIn)
	var reads int
	require.NoError(t, store.QueryRowContext(ctx, "SELECT last_value FROM search_text_reads").Scan(&reads))
	require.Equal(t, 1, reads)
}

// Building a comment's search vector is most of the cost of matching comments,
// so a search must read the stored one.
func TestSearchFTSUsesStoredCommentVectors(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "example", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "server error request counted", Author: "tester"})
	require.NoError(t, err)
	countSearchTextReads(t, store)
	reads := func(query string) (count int) {
		_, err := store.ExecContext(ctx, "ALTER SEQUENCE search_text_reads RESTART")
		require.NoError(t, err)
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.NoError(t, store.QueryRowContext(ctx,
			"SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM search_text_reads").Scan(&count))
		return count
	}
	require.Zero(t, reads("server"))
	require.Zero(t, reads("server error request"))
}

func TestSearchCommentPage(t *testing.T) {
	if testing.Short() {
		t.Skip("requires isolated PostgreSQL")
	}
	t.Cleanup(pgstore.CountStatementsForTest())
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.CheckSearchCommentPage(t, store)
}

func TestSearchFTS_ExactUnaccentWords(t *testing.T) {
	if testing.Short() {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	cases := []struct {
		name string
		word string
	}{
		{"greek_final_sigma", "κόσμος"},
		{"greek_logos", "λόγος"},
		{"micro_sign", "\u00b5s"},
		{"phi_symbol", "\u03d5άση"},
		{"armenian_ech_yiwn", "և"},
		{"decomposed_cyrillic", "и\u0306од"},
		{"decomposed_hiragana", "か\u3099"},
		{"decomposed_hangul", "\u1112\u1161\u11ab\u1100\u1173\u11af"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inTitle, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: tc.word, Author: "tester",
			})
			require.NoError(t, err)
			inComment, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "comment-holder", Author: "tester",
			})
			require.NoError(t, err)
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: inComment.ID, Body: tc.word, Author: "tester",
			})
			require.NoError(t, err)

			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.word})
			require.NoError(t, err)
			require.Len(t, hits, 2, "all: query %+q", tc.word)
			got := map[int64][]string{}
			for _, hit := range hits {
				got[hit.Issue.ID] = hit.MatchedIn
			}
			require.Equal(t, []string{"title"}, got[inTitle.ID], "all title: query %+q", tc.word)
			require.Equal(t, []string{"comments"}, got[inComment.ID], "all comment: query %+q", tc.word)

			anyHits, err := store.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: tc.word})
			require.NoError(t, err)
			require.Len(t, anyHits, 1, "any: query %+q", tc.word)
			require.Equal(t, inTitle.ID, anyHits[0].Issue.ID, "any: query %+q", tc.word)
			require.Equal(t, []string{"title"}, anyHits[0].MatchedIn, "any: query %+q", tc.word)
		})
	}
}
