package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

// CheckSelectedCommentPayloadSize verifies that selecting a comment does not
// transfer unrelated comment bodies embedded in issue snapshots and moves.
func CheckSelectedCommentPayloadSize(t *testing.T, store db.Storage, query func(context.Context, string, ...any) (*sql.Rows, error), exec func(context.Context, string, ...any) (sql.Result, error), bind func(int) string, uidExpr string) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	destination, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Discussion", Author: "actor"})
	require.NoError(t, err)
	comments := make([]db.Comment, 0, 81)
	body := strings.Repeat("x", 16384)
	for i := range 81 {
		c, _, err := store.CreateComment(selection.WithRequest(ctx, fmt.Sprintf("writer%d", i)), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: body})
		require.NoError(t, err)
		comments = append(comments, c)
	}
	moved, _, err := store.CreateComment(selection.WithRequest(ctx, "movedwriter"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "moved"})
	require.NoError(t, err)
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "actor"})
	require.NoError(t, err)
	snapshotOnly, _, err := store.CreateComment(selection.WithRequest(ctx, "snapshotwriter"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Body: "snapshot only"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, destination.ID, "actor")
	require.NoError(t, err)
	// Leave snapshot and move evidence as the only creation evidence.
	_, err = exec(ctx, `DELETE FROM events WHERE type = 'issue.commented'`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		comment  db.Comment
		expected string
	}{{"snapshot-only", snapshotOnly, "snapshotwriter"}, {"moved", moved, "movedwriter"}, {"case-variant", comments[1], "writer1"}} {
		selected := tc.comment
		if tc.name == "case-variant" {
			selected.UID = strings.ToLower(selected.UID)
		}
		t.Run(tc.name, func(t *testing.T) {
			docs := []db.IssueDocumentComment{{CommentUID: strings.ToUpper(selected.UID)}}
			require.NoError(t, db.SnapshotCommentDisplays(ctx, query, issue.ID, bind, docs))
			var bytes int
			counting := func(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
				rows, err := query(ctx, q, args...)
				if err != nil {
					return nil, err
				}
				for rows.Next() {
					var uid, origin, typ, created string
					var issue, payload sql.NullString
					var physical, counter int64
					if err := rows.Scan(&uid, &origin, &typ, &issue, &physical, &counter, &created, &payload); err != nil {
						_ = rows.Close()
						return nil, err
					}
					bytes += len(payload.String)
				}
				err = rows.Err()
				_ = rows.Close()
				if err != nil {
					return nil, err
				}
				return query(ctx, q, args...)
			}
			require.NoError(t, db.HydrateCommentDisplays(ctx, counting, []*db.Comment{&selected}, bind, uidExpr))
			require.JSONEq(t, string(docs[0].AttributedTeammate), fmt.Sprintf("%q", *selected.AttributedTeammate))
			require.Equal(t, tc.expected, *selected.AttributedTeammate)
			require.Less(t, bytes, len(body)*10, "selected comment should not load all snapshot bodies")
		})
	}
}
