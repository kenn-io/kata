package sqlitestore_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: schema 61 upgrades to 62 in place by building the close
// idempotency index from existing rows, matching a fresh install, and a close
// receipt written before the upgrade is still found by its key.
func TestCloseIdempotencyIndexUpgradeVersion61InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	first := d
	t.Cleanup(func() { _ = first.Close() })
	project, err := d.CreateProject(ctx, "close-key-upgrade")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Closed with a key", Author: "worker"})
	require.NoError(t, err)
	_, _, changed, err := d.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: issue.ID, ExpectedProjectID: project.ID, Reason: "done", Actor: "worker",
		Message:        "closed before the upgrade with a retry key",
		Evidence:       []db.Evidence{{Type: "commit", SHA: "abcdef1"}},
		IdempotencyKey: "retry-key", IdempotencyFingerprint: "fingerprint",
	})
	require.NoError(t, err)
	require.True(t, changed)
	definition := func(d *sqlitestore.Store) string {
		t.Helper()
		var sql string
		require.NoError(t, d.QueryRowContext(ctx, `SELECT COALESCE(max(sql),'') FROM sqlite_master WHERE type='index' AND name='idx_events_close_idempotency'`).Scan(&sql))
		return sql
	}
	fresh := definition(d)
	require.NotEmpty(t, fresh)
	_, err = d.ExecContext(ctx, `DROP INDEX idx_events_close_idempotency`)
	require.NoError(t, err)
	dropCloseMessageSearch(t, d)
	_, err = d.ExecContext(ctx, `UPDATE meta SET value='61' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.True(t, sqlitestore.UpgradesInPlace(61))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	d, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	version, err := d.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definition(d), "migrated and fresh schemas must agree")
	match, err := d.LookupIssueMutationIdempotency(ctx, project.ID, "issue.closed", "retry-key", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, issue.ID, match.IssueID)
	require.Equal(t, "fingerprint", match.Fingerprint)
}

// Restore the schema shared by upgrade fixtures before version 63.
func dropCloseMessageSearch(t *testing.T, d *sqlitestore.Store) {
	t.Helper()
	_, err := d.ExecContext(t.Context(), `DROP TRIGGER events_ai_close_fts;
 DROP TRIGGER events_ad_close_fts;
 DROP TABLE close_messages_fts`)
	require.NoError(t, err)
}
