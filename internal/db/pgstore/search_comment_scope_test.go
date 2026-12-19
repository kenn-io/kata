package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestSearchCommentPeersRespectIssueScope(t *testing.T) {
	store, _ := openConformanceStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	var issues []db.Issue
	for _, uid := range []string{"01AAAAAAAAAAAAAAAAAAABCDEF", "01BBBBBBBBBBBBBBBBBBABCDEF"} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Packing", Author: "tester"})
		require.NoError(t, err)
		issues = append(issues, issue)
		comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "amber crates"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, "UPDATE comments SET uid=$1 WHERE id=$2", uid, comment.ID)
		require.NoError(t, err)
	}
	hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "amber", IssueScope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issues[1].UID}})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.NotNil(t, hits[0].MatchedComment)
	assert.Equal(t, []string{"01BBBBBBBBBBBBBBBBBBABCDEF"}, hits[0].MatchedComment.SuffixPeerUIDs)
}
