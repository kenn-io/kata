package sqlitestore_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

var commentFindingColumns = []string{"finding_severity", "finding_scope", "finding_key", "finding_disposition"}

// dropCommentFindingColumns returns comments to its shape before schema 66.
// Every fixture stamped below 66 calls it.
func dropCommentFindingColumns(ctx context.Context, t *testing.T, d *sqlitestore.Store) {
	t.Helper()
	for _, column := range commentFindingColumns {
		_, err := d.ExecContext(ctx, `ALTER TABLE comments DROP COLUMN `+column)
		require.NoError(t, err)
	}
}

// commentsColumns lists the comments table's columns in order with their
// declared type, nullability and default.
func commentsColumns(ctx context.Context, t *testing.T, d *sqlitestore.Store) []string {
	t.Helper()
	rows, err := d.QueryContext(ctx, `SELECT name || ' ' || type || ' ' || "notnull" || ' ' || COALESCE(dflt_value, '') FROM pragma_table_info('comments') ORDER BY cid`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		columns = append(columns, column)
	}
	require.NoError(t, rows.Err())
	return columns
}

// Contract: schema 62 upgrades to 66 in place by adding the nullable finding
// columns, keeping existing comments as plain comments, and accepting findings.
func TestCommentFindingsUpgradeVersion62InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Task", Author: "worker"})
	require.NoError(t, err)
	existing, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Existing comment"})
	require.NoError(t, err)
	dropCommentFindingColumns(ctx, t, d)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.True(t, sqlitestore.UpgradesInPlace(62))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	comments, err := d.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, existing.UID, comments[0].UID)
	require.Equal(t, db.CommentFinding{}, comments[0].CommentFinding)
	finding, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Finding", FindingSeverity: "blocker"})
	require.NoError(t, err)
	require.Equal(t, "blocker", finding.FindingSeverity)

	fresh, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	require.Equal(t, commentsColumns(ctx, t, fresh), commentsColumns(ctx, t, d), "upgraded comments table must match a fresh one")
}
