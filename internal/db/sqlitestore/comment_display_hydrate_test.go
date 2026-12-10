package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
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

// SQLite's bind-parameter ceiling (32,766) broke repeated IN (...) lists once
// an issue exceeded 10,921 comments. Passing selected UIDs as one JSON array
// keeps parameter count constant regardless of selection size.
func TestHydrateCommentDisplaysHandlesLargeCommentSelection(t *testing.T) {
	ctx := t.Context()
	store, _, issue := incrementalTestStore(t)
	first, _, err := store.CreateComment(selection.WithRequest(ctx, "writer-a"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "first"})
	require.NoError(t, err)
	second, _, err := store.CreateComment(selection.WithRequest(ctx, "writer-b"), db.CreateCommentParams{IssueID: issue.ID, Author: "actor", Teammate: "route", Body: "second"})
	require.NoError(t, err)
	first.AttributedTeammate = nil
	second.AttributedTeammate = nil

	const syntheticCount = 12000
	comments := make([]*db.Comment, 0, syntheticCount+2)
	comments = append(comments, &first)
	//nolint:kennlint // benchtest: crosses SQLite's non-injectable 32,766 bind-parameter ceiling (3*N > 32,766 for N > 10,922)
	for i := range syntheticCount {
		comments = append(comments, &db.Comment{IssueID: issue.ID, UID: fmt.Sprintf("01TESTLARGE%015d", i)})
	}
	comments = append(comments, &second)

	var argCount int
	query := func(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
		argCount = len(a)
		return store.QueryContext(ctx, q, a...)
	}
	require.NoError(t, db.HydrateCommentDisplays(ctx, query, comments, func(int) string { return "?" }, db.SQLiteCommentUIDExpr))
	require.Equal(t, 3, argCount, "selected-comment hydration must stay at fixed bind parameters")
	require.NotNil(t, first.AttributedTeammate)
	require.Equal(t, "writer-a", *first.AttributedTeammate)
	require.NotNil(t, second.AttributedTeammate)
	require.Equal(t, "writer-b", *second.AttributedTeammate)
}
