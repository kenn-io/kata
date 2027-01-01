package dbtest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// LinkList returns a text that starts with "checkout" and lists links. On
// PostgreSQL, 10,500 links (672 KB) are too many to index, and 10,000 fit only
// without the parts of each link.
func LinkList(links int) string {
	var b strings.Builder
	b.WriteString("checkout report\n")
	for i := range links {
		fmt.Fprintf(&b, "- https://example.com/reference/%05d/broken-page/section-%05d\n", i, i)
	}
	return b.String()
}

// A text too long for the search index is still saved, and the words at its
// start are found.
func checkSearchLongText(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "long-text-project")
	require.NoError(t, err)
	text := LinkList(10_500)
	created, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "created", Body: text, Author: "tester"})
	require.NoError(t, err)
	commented, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "commented", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: commented.ID, Body: text, Author: "tester"})
	require.NoError(t, err)

	want := map[int64][]string{created.ID: {"body"}, commented.ID: {"comments"}}
	// A word, a part of a link, and a whole link.
	for _, query := range []string{"checkout", "reference/00001", "https://example.com/reference/00001/broken-page/section-00001"} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err)
		got := map[int64][]string{}
		for _, hit := range hits {
			got[hit.Issue.ID] = hit.MatchedIn
		}
		require.Equal(t, want, got, query)
	}
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "created checkout"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, []string{"title", "body"}, hits[0].MatchedIn)
	return nil
}
