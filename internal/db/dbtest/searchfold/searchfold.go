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

// Run checks kit's matching examples against the board text
// box, the task pickers, and full-text search, and the board's owner box. partWords holds the queries
// whose match lies inside a word, which full-text search doesn't find.
func Run(t *testing.T, open func(*testing.T) db.Storage, partWords map[string]bool) {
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

		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: example.Query})
		require.NoError(t, err)
		var searched []string
		for _, hit := range hits {
			searched = append(searched, hit.Issue.UID)
		}
		check("search", searched, example.Match && !partWords[example.Query], inTitle, inBody, inComment, inClose)
	}

	// The board's owner box takes a whole name.
	project, err := store.CreateProject(ctx, "fold-owner")
	require.NoError(t, err)
	owner := "Müller"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "0", Owner: &owner, Author: "user-a",
	})
	require.NoError(t, err)
	for typed, want := range map[string]int{"muller": 1, "MÜLLER": 1, "mull": 0} {
		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", ProjectUID: project.UID, Owner: typed})
		require.NoError(t, err)
		require.Len(t, snapshot.Issues, want, "owner %q", typed)
		if want > 0 {
			require.Equal(t, issue.UID, snapshot.Issues[0].UID)
		}
	}
}
