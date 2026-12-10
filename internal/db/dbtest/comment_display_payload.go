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

// CheckSelectedCommentPayloadSize verifies that selecting a comment recovers
// its retained contributor from snapshot and move payloads without transferring
// unrelated comment bodies.
func CheckSelectedCommentPayloadSize(t *testing.T, store db.Storage, query func(context.Context, string, ...any) (*sql.Rows, error), exec func(context.Context, string, ...any) (sql.Result, error), bind func(int) string, uidExpr string) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "source")
	require.NoError(t, err)
	destination, err := store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	body := strings.Repeat("x", 4096)
	const unrelatedCount = 12
	discuss := func(project db.Project) (db.Issue, []db.Comment) {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "actor"})
		require.NoError(t, err)
		comments := make([]db.Comment, 0, unrelatedCount)
		for i := range unrelatedCount {
			c, _, err := store.CreateComment(selection.WithRequest(ctx, fmt.Sprintf("writer%d", i)), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: body})
			require.NoError(t, err)
			comments = append(comments, c)
		}
		return issue, comments
	}
	issue, _ := discuss(source)
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "actor"})
	require.NoError(t, err)
	snapshotOnly, _, err := store.CreateComment(selection.WithRequest(ctx, "snapshotwriter"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "snapshot only"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, destination.ID, "actor")
	require.NoError(t, err)
	// A move between federated projects embeds the issue snapshot, with every
	// comment body, in the issue.moved payload. The routing teammate differs from
	// the display so only that payload can supply the moved comment's label.
	var federated [2]db.Project
	for i, name := range []string{"federated-source", "federated-destination"} {
		federated[i], err = store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, federated[i].ID, "actor")
		require.NoError(t, err)
	}
	movedIssue, _ := discuss(federated[0])
	moved, _, err := store.CreateComment(selection.WithRequest(ctx, "movedwriter"), db.CreateCommentParams{IssueID: movedIssue.ID, Author: "actor", Teammate: "route", Body: "moved"})
	require.NoError(t, err)
	movedIssue, err = store.IssueByID(ctx, movedIssue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: movedIssue.ID, FromProjectID: federated[0].ID, ToProjectID: federated[1].ID, IfMatchRev: movedIssue.Revision, Actor: "actor"})
	require.NoError(t, err)
	var embedded int
	rows, err := query(ctx, `SELECT payload FROM events WHERE type = 'issue.moved' AND issue_uid = `+bind(1), movedIssue.UID)
	require.NoError(t, err)
	for rows.Next() {
		var payload string
		require.NoError(t, rows.Scan(&payload))
		embedded += len(payload)
	}
	require.NoError(t, rows.Close())
	require.Greater(t, embedded, len(body)*(unrelatedCount-1), "move should embed the comment snapshot")
	// Leave snapshot and move evidence as the only creation evidence.
	_, err = exec(ctx, `DELETE FROM events WHERE type = 'issue.commented'`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		issueID  int64
		comment  db.Comment
		expected string
	}{
		{"snapshot-only", issue.ID, snapshotOnly, "snapshotwriter"},
		{"moved", movedIssue.ID, moved, "movedwriter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := tc.comment
			selected.AttributedTeammate = nil
			docs := []db.IssueDocumentComment{{CommentUID: selected.UID}}
			require.NoError(t, db.SnapshotCommentDisplays(ctx, query, tc.issueID, bind, docs))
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
			require.NotNil(t, selected.AttributedTeammate)
			require.JSONEq(t, string(docs[0].AttributedTeammate), fmt.Sprintf("%q", *selected.AttributedTeammate))
			require.Equal(t, tc.expected, *selected.AttributedTeammate)
			require.Less(t, bytes, len(body)*4, "selected comment should not load all snapshot bodies")
		})
	}
}
