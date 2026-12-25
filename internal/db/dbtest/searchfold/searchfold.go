// Package searchfold checks on a storage backend that search ignores case and
// accents.
package searchfold

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

// Run checks kit's matching examples against the board text box, the task
// pickers, and (when checkFTS is true) full-text search, and checks that
// full-width digits match only whole words while still matching inside
// unspaced script words. partWords holds the queries whose match lies inside a
// word, which full-text search doesn't find.
func Run(t *testing.T, open func(*testing.T) db.Storage, checkFTS bool, partWords map[string]bool) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok)
	ctx := t.Context()

	// The picker and board also match project names and short IDs, so both are
	// spelled so that no example query is found in them.
	issues := 0
	for n, example := range textmatchtest.Examples() {
		project, err := store.CreateProject(ctx, fmt.Sprintf("p%d", n))
		require.NoError(t, err)
		// "0" is a title no example query finds.
		create := func(title, body string) db.Issue {
			issues++
			uid := fmt.Sprintf("01ARZ3NDEKTSV4RR%010d", issues)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, UID: uid, ShortIDOverride: uid[len(uid)-4:],
				Title: title, Body: body, Author: "user-a",
			})
			require.NoError(t, err)
			return issue
		}
		inTitle := create(example.Text, "")
		inBody := create("0", example.Text)
		inComment := create("0", "")
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inComment.ID, Author: "user-a", Body: example.Text})
		require.NoError(t, err)
		inClose := create("0", "")
		_, _, _, err = store.CloseIssue(ctx, inClose.ID, "wontfix", "user-a", example.Text, nil)
		require.NoError(t, err)

		label := fmt.Sprintf("%+q in %+q", example.Query, example.Text)
		check := func(surface string, found []string, want bool, issues ...db.Issue) {
			for i, issue := range issues {
				if want {
					require.Contains(t, found, issue.UID, "%s: %s, issue %d", surface, label, i)
				} else {
					require.NotContains(t, found, issue.UID, "%s: %s, issue %d", surface, label, i)
				}
			}
		}

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", ProjectUID: project.UID, Text: example.Query})
		require.NoError(t, err)
		var shown []string
		for _, issue := range snapshot.Issues {
			shown = append(shown, issue.UID)
		}
		check("board", shown, example.Match, inTitle, inBody, inComment)

		references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{ProjectUID: project.UID, Query: example.Query, Limit: 20})
		require.NoError(t, err)
		var picked []string
		for _, reference := range references.Issues {
			picked = append(picked, reference.UID)
		}
		check("picker", picked, example.Match, inTitle)

		if checkFTS {
			hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: example.Query})
			require.NoError(t, err)
			var searched []string
			for _, hit := range hits {
				searched = append(searched, hit.Issue.UID)
			}
			check("search", searched, example.Match && !partWords[example.Query], inTitle, inBody, inComment, inClose)
		}
	}

	// Full-width digits match whole words only (including matched-in flags),
	// while digits attached to unspaced script text still match inside it.
	project, err := store.CreateProject(ctx, "fullwidth-digits")
	require.NoError(t, err)
	for _, spec := range []struct{ title, body string }{
		{"x2024z", ""},
		{"x２０２４z", ""},
	} {
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: spec.title, Body: spec.body, Author: "user-a",
		})
		require.NoError(t, err)
	}
	bodyOnly, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "x2024z", Body: "release 2024", Author: "user-a",
	})
	require.NoError(t, err)
	for _, query := range []string{"２０２４", "2024 ２０２４"} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: query})
		require.NoError(t, err, "query %q", query)
		require.Len(t, hits, 1, "query %q", query)
		require.Equal(t, bodyOnly.UID, hits[0].Issue.UID, "query %q", query)
		require.Equal(t, []string{"body"}, hits[0].MatchedIn, "query %q", query)
	}
	unspaced, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "订单１２３４５６号", Author: "user-a",
	})
	require.NoError(t, err)
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "订单１２３"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, unspaced.UID, hits[0].Issue.UID)
	require.Equal(t, []string{"title"}, hits[0].MatchedIn)
}
