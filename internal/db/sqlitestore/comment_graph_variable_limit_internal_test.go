package sqlitestore

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// A scope larger than SQLite's bind-variable limit must still read. A separate
// single-connection handle has its limit lowered so a small scope crosses it.
func TestCommentGraphScopeExceedsVariableLimit(t *testing.T) {
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	p, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	source, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "worker", Title: "Source"})
	require.NoError(t, err)
	target, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "worker", Title: "Target"})
	require.NoError(t, err)
	finding, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "worker", Body: "Finding"})
	require.NoError(t, err)
	reply, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "worker", Body: "Reply", ReplyToUID: finding.UID, ReplyKind: "reply"})
	require.NoError(t, err)

	const limit = 30
	limited, err := sql.Open("sqlite", "file:"+sqliteURIPath(d.Path())+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	limited.SetMaxOpenConns(1)
	limited.SetMaxIdleConns(1)
	limited.SetConnMaxLifetime(0)
	conn, err := limited.Conn(ctx)
	require.NoError(t, err)
	_, err = sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, limit)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	original := d.DB
	d.DB = limited
	d.readQ = limited
	t.Cleanup(func() { d.DB, d.readQ = original, original; _ = limited.Close() })

	large := []int64{source.ID}
	for i := range int64(2 * limit) {
		large = append(large, 1_000_000+i) // distinct IDs with no issue row
	}

	graph, err := d.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: p.ID, AllowedIssueIDs: large})
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)

	for _, reference := range []*db.CommentGraphReference{
		{UID: reply.UID},
		{Suffix: strings.ToLower(reply.UID[len(reply.UID)-6:]), IssueID: source.ID},
	} {
		graph, err = d.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: p.ID, AllowedIssueIDs: large, Reference: reference})
		require.NoError(t, err)
		require.Len(t, graph.Comments, 1)
		require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)
	}

	graph, err = d.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: p.ID, AllowedIssueIDs: large, SelectedIssueID: source.ID})
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Empty(t, graph.Comments[0].Comment.ReplyToUID, "hidden target must be redacted")
	require.Contains(t, graph.CommentUIDsByProject[p.ID], reply.UID)

	snapshot, err := d.ReadUISnapshot(ctx, db.UISnapshotQuery{ProjectUID: p.UID, SelectedIssueUID: source.UID, AllowedIssueIDs: large})
	require.NoError(t, err)
	require.Equal(t, "available", snapshot.SelectedState)
	require.Len(t, snapshot.CommentGraph.Comments, 1)
	require.Equal(t, reply.UID, snapshot.CommentGraph.Comments[0].Comment.UID)
}
