package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

// checkRestrictedSearchReads proves that search never returns an issue from a
// project outside the caller's project boundary, with filters bound before
// and after that boundary so every placeholder lands on its own value.
func checkRestrictedSearchReads(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	visible, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	hidden, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	create := func(projectID int64, title string, labels ...string) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "runnerrefused", Author: "tester"})
		require.NoError(t, err)
		for _, label := range labels {
			_, err := store.AddLabel(ctx, issue.ID, label, "tester")
			require.NoError(t, err)
		}
		return issue
	}
	visibleIssue := create(visible.ID, "visible task", "bug", "urgent")
	hiddenIssue := create(hidden.ID, "hidden task", "bug", "urgent")
	create(hidden.ID, "hidden excluded task", "bug", "urgent", "blocked")
	params := func(projectID int64, query string) db.SearchFTSParams {
		return db.SearchFTSParams{ProjectID: projectID, Query: query, Status: "open", Limit: 20, Labels: []string{"bug", "urgent"}, ExcludeLabels: []string{"blocked"}}
	}
	onlyVisible := db.WithAuthorizedProjects(ctx, []string{visible.UID})
	onlyHidden := db.WithAuthorizedProjects(ctx, []string{hidden.UID})
	global := params(0, "runnerrefused")
	global.StableOrder, global.Limit = true, 1
	hits, err := store.SearchFTS(onlyHidden, global)
	require.NoError(t, err)
	require.Equal(t, []int64{hiddenIssue.ID}, searchCandidateIDs(hits))

	global.AllowedProjectIDs = []int64{hidden.ID}
	hits, err = store.SearchFTS(ctx, global)
	require.NoError(t, err)
	require.Equal(t, []int64{hiddenIssue.ID}, searchCandidateIDs(hits))
	for _, ids := range [][]int64{{visible.ID}, {}} {
		global.AllowedProjectIDs = ids
		hits, err = store.SearchFTS(onlyHidden, global)
		require.NoError(t, err)
		require.Empty(t, hits)
	}

	for name, search := range map[string]func(context.Context, db.SearchFTSParams) ([]db.SearchCandidate, error){"all": store.SearchFTS, "any": store.SearchFTSAny} {
		t.Run(name, func(t *testing.T) {
			query := "runnerrefused"
			if name == "any" {
				query = "task"
			}
			hits, err := search(ctx, params(hidden.ID, query))
			require.NoError(t, err)
			assert.Equal(t, []int64{hiddenIssue.ID}, searchCandidateIDs(hits), "unrestricted control")

			hits, err = search(onlyVisible, params(hidden.ID, query))
			require.NoError(t, err)
			assert.Empty(t, searchCandidateIDs(hits), "a hidden project's issue never surfaces")
			hits, err = search(onlyHidden, params(visible.ID, query))
			require.NoError(t, err)
			assert.Empty(t, searchCandidateIDs(hits))
			hits, err = search(onlyVisible, params(visible.ID, query))
			require.NoError(t, err)
			assert.Equal(t, []int64{visibleIssue.ID}, searchCandidateIDs(hits), "the admitted project still matches")

			scoped := params(visible.ID, query)
			scoped.AllowedIssueIDs = []int64{visibleIssue.ID}
			scoped.IssueScope = &db.APITokenScope{RootIssueUID: visibleIssue.UID, ProjectUID: visible.UID}
			hits, err = search(onlyVisible, scoped)
			require.NoError(t, err)
			assert.Equal(t, []int64{visibleIssue.ID}, searchCandidateIDs(hits), "values bound after the boundary keep their positions")
			scoped.IssueScope = &db.APITokenScope{RootIssueUID: hiddenIssue.UID, ProjectUID: hidden.UID}
			hits, err = search(onlyVisible, scoped)
			require.NoError(t, err)
			assert.Empty(t, searchCandidateIDs(hits), "a scope rooted in a hidden project admits nothing")
		})
	}
	return nil
}

// CheckSearchCommentPage verifies that a page shares one scoped read, even
// when a comment outside the subtree has the same handle as the root's.
func CheckSearchCommentPage(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	create := func(parent ...db.InitialLink) (db.Issue, db.Comment) {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Packing", Author: "tester", Links: parent})
		require.NoError(t, err)
		comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "amber crates"})
		require.NoError(t, err)
		return issue, comment
	}
	_, hidden := create()
	root, visible := create()
	_, err = store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, "UPDATE comments SET uid=$1 WHERE id=$2", "01AAAAAAAAAAAAAAAAAA"+visible.UID[20:], hidden.ID)
	require.NoError(t, err)
	for range 20 {
		create(db.InitialLink{Type: "parent", ToNumber: root.ID})
	}
	p := db.SearchFTSParams{ProjectID: project.ID, Query: "amber", StableOrder: true, Limit: 21, IssueScope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}}
	hits, err := store.SearchFTS(ctx, p)
	require.NoError(t, err)
	require.Len(t, hits, 21)
	t.Run("page beyond bind limit", func(t *testing.T) {
		page := make([]db.SearchCandidate, 1<<16)
		for i := range page {
			page[i].MatchedComment = &db.SearchCommentMatch{ID: -int64(i + 1)}
		}
		page[0] = hits[0]
		page[0].MatchedComment = &db.SearchCommentMatch{ID: visible.ID, Body: visible.Body}
		require.NoError(t, store.SearchComments(ctx, p, page))
		require.Equal(t, visible.UID, page[0].MatchedComment.UID)
	})
	var statements sqlcount.Counter
	require.NoError(t, store.SearchComments(statements.Context(ctx), p, hits[:20]))
	require.EqualValues(t, 1, statements.Count())
	require.Equal(t, visible.UID, hits[0].MatchedComment.UID)
	for _, hit := range hits[:20] {
		require.Equal(t, "amber crates", hit.MatchedComment.Excerpt)
		require.Equal(t, []string{hit.MatchedComment.UID}, hit.MatchedComment.SuffixPeerUIDs)
	}
	require.Empty(t, hits[20].MatchedComment.Excerpt)
	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{IssueID: root.ID, CommentUID: visible.UID, Actor: "tester", Body: "unrelated"})
	require.NoError(t, err)
	require.NoError(t, store.SearchComments(ctx, p, hits[:1]))
	assert.Equal(t, "amber crates", hits[0].MatchedComment.Excerpt)

	newest, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: root.ID, Author: "tester", Body: "amber boxes"})
	require.NoError(t, err)
	older, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: root.ID, Author: "tester", Body: "amber bags"})
	require.NoError(t, err)
	_, err = store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, "UPDATE comments SET created_at=CASE WHEN id=$1 THEN '2001-01-01T00:00:00Z' ELSE '2001-01-01T00:00:00.500000000Z' END WHERE id IN ($1,$2)", older.ID, newest.ID)
	require.NoError(t, err)
	hits, err = store.SearchFTS(ctx, p)
	require.NoError(t, err)
	require.NotEmpty(t, hits)
	require.NoError(t, store.SearchComments(ctx, p, hits[:1]))
	assert.Equal(t, newest.UID, hits[0].MatchedComment.UID)
	assert.Equal(t, "amber boxes", hits[0].MatchedComment.Excerpt)
}
