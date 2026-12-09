package sqlitestore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestHydrateCommentDisplaysReadsOnlySelectedCommentHistory(t *testing.T) {
	ctx := t.Context()
	store, _, issue := incrementalTestStore(t)
	first, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "a", Body: "selected"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "b", Body: "unrelated"})
	require.NoError(t, err)
	var queryText string
	var args []any
	query := func(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
		queryText, args = q, a
		return store.QueryContext(ctx, q, a...)
	}
	require.NoError(t, db.HydrateCommentDisplays(ctx, query, []*db.Comment{&first}, func(int) string { return "?" }, db.SQLiteCommentUIDExpr))
	rows, err := store.QueryContext(ctx, queryText, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		count++
	}
	require.NoError(t, rows.Err())
	require.LessOrEqual(t, count, 4, "only issue creation and snapshot, selected comment creation and selected comment row are needed")
}
