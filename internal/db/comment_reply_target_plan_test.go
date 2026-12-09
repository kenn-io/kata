package db

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Missing reply targets must use an indexed probe rather than scan event history.
func TestPurgedReplyTargetEvidenceUsesReplyIndex(t *testing.T) {
	pool, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	schema, err := os.ReadFile("sqlitestore/schema.sql")
	require.NoError(t, err)
	_, err = pool.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	rows, err := pool.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+commentGraphPurgedTargetEvidenceSQL(func(int) string { return "?" }, SQLiteCommentReplyTargetUIDExpr), "missing")
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	joined := strings.Join(plan, "\n")
	require.Contains(t, joined, "USING INDEX idx_events_reply_to", "plan: %s", joined)
	require.NotContains(t, joined, "SCAN e", "plan: %s", joined)
}

func TestPurgedReplyTargetPreservesOpaqueSpelling(t *testing.T) {
	pool, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	_, err = pool.ExecContext(t.Context(), `CREATE TABLE events(type TEXT, payload TEXT, related_issue_uid TEXT); CREATE TABLE purge_log(issue_uid TEXT); INSERT INTO purge_log VALUES ('issue'); INSERT INTO events VALUES ('issue.commented', '{"reply_to_uid":"Comment-A"}', 'issue')`)
	require.NoError(t, err)
	tx, err := pool.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	removed, err := commentGraphPurgedTargetEvidence(t.Context(), tx, "comment-a", func(int) string { return "?" }, SQLiteCommentReplyTargetUIDExpr)
	require.NoError(t, err)
	require.False(t, removed, "opaque IDs must not match by letter case")
}
