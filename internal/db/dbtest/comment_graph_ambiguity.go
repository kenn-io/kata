package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
)

// CheckSelectedCommentGraphAmbiguity compares scoped and project-wide reply projection.
func CheckSelectedCommentGraphAmbiguity(t *testing.T, store db.Storage, exec func(context.Context, string, ...any) (sql.Result, error), bind func(int) string) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "ambiguity-project")
	require.NoError(t, err)
	issues := make([]db.Issue, 3)
	for i := range issues {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "actor", Title: "Discussion"})
		require.NoError(t, createErr)
		issues[i] = issue
	}
	first, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issues[0].ID, Author: "actor", Body: "first"})
	require.NoError(t, err)
	second, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issues[1].ID, Author: "actor", Body: "second"})
	require.NoError(t, err)
	_, err = exec(ctx, `UPDATE comments SET uid=lower(`+bind(1)+`) WHERE id=`+bind(2), first.UID, second.ID)
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issues[2].ID, Author: "actor", Body: "reply"})
	require.NoError(t, err)
	_, err = exec(ctx, `UPDATE comments SET reply_to_uid=lower(`+bind(1)+`), reply_kind='reply' WHERE id=`+bind(2), first.UID, reply.ID)
	require.NoError(t, err)
	for _, selected := range []int64{0, issues[0].ID} {
		graph, readErr := store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: project.ID, SelectedIssueID: selected})
		require.NoError(t, readErr)
		records := make([]commentref.Record, 0, len(graph.Comments))
		for _, record := range graph.Comments {
			records = append(records, commentref.Record{Comment: record.Comment, IssueUID: record.IssueUID})
		}
		found := false
		for _, record := range commentref.Project(records, nil) {
			if record.UID == reply.UID {
				found = true
				require.NotNil(t, record.Reply)
				require.Equal(t, "pending", record.Reply.Status, "selected issue %d", selected)
			}
		}
		require.True(t, found)
	}
}
