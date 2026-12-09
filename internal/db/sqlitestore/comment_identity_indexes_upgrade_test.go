package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: schema 60 upgrades to 62 in place by building the reply-target
// handle and provenance identity indexes, matching a fresh install.
func TestCommentReplyToHandleIndexUpgradeVersion60InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := d.CreateProject(ctx, "reply-project")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Discussion", Author: "worker"})
	require.NoError(t, err)
	target, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "Claim"})
	require.NoError(t, err)
	_, _, err = d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "reviewer", Body: "Agreed", ReplyToUID: target.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	definition := func(d *sqlitestore.Store) map[string]string {
		t.Helper()
		rows, err := d.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type='index' AND name IN ('idx_comments_reply_to_handle','idx_federation_entity_provenance_upper','idx_events_reply_to_lower')`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var name, ddl string
			require.NoError(t, rows.Scan(&name, &ddl))
			out[name] = ddl
		}
		require.NoError(t, rows.Err())
		return out
	}
	fresh := definition(d)
	require.Len(t, fresh, 3)
	for _, name := range []string{"idx_comments_reply_to_handle", "idx_federation_entity_provenance_upper", "idx_events_reply_to_lower"} {
		_, err = d.ExecContext(ctx, `DROP INDEX `+name)
		require.NoError(t, err)
	}
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='60' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.True(t, sqlitestore.UpgradesInPlace(60))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definition(d), "migrated and fresh schemas must agree")
}
