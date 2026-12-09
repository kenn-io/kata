package sqlitestore

import (
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestSnapshotRetainsCommentContributor(t *testing.T) {
	ctx := t.Context()
	store, _, issue := incrementalTestStore(t)
	_, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "note"})
	require.NoError(t, err)
	tx, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	comments, err := federationIssueComments(ctx, tx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.JSONEq(t, `"writer"`, string(comments[0].AttributedTeammate))
}

func TestMoveOnlyHistoryKeepsCaseVariantContributorsDistinct(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	source, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	comment, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "one"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `INSERT INTO comments(uid,issue_id,author,body,created_at,teammate) SELECT lower(uid),issue_id,author,'two',created_at,'other' FROM comments WHERE id=?`, comment.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "actor"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `DELETE FROM events WHERE issue_uid=? AND type!='issue.moved'`, issue.UID)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	byID := make(map[string]string)
	for _, c := range comments {
		require.NotNil(t, c.AttributedTeammate)
		byID[c.UID] = *c.AttributedTeammate
	}
	require.Equal(t, "writer", byID[comment.UID])
	require.Equal(t, "other", byID[strings.ToLower(comment.UID)])
}

func TestMoveRetainsCommentContributor(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	source, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	comment, _, err := store.CreateComment(selection.WithRequest(ctx, "writer"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "note"})
	require.NoError(t, err)
	moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "actor"})
	require.NoError(t, err)
	require.NotEmpty(t, moved.Events)
	var payload struct {
		Contributions map[string]string `json:"comment_display_contributions"`
	}
	require.NoError(t, json.Unmarshal([]byte(moved.Events[0].Payload), &payload))
	require.Equal(t, "writer", payload.Contributions[comment.UID])
}
