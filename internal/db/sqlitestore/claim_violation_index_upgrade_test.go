package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestClaimViolationIndexUpgradeVersion62InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var fresh string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='idx_events_claim_violated'`).Scan(&fresh))
	_, err = store.ExecContext(ctx, `ALTER TABLE api_tokens DROP COLUMN access`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `DROP INDEX idx_issue_claims_issue; DROP INDEX idx_pending_claim_requests_issue; DROP INDEX idx_events_claim_violated; UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	var upgraded string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='idx_events_claim_violated'`).Scan(&upgraded))
	require.Equal(t, fresh, upgraded)
	_, count, err := store.UnresolvedClaimViolationsForProject(ctx, project.ID, 5)
	require.NoError(t, err)
	require.Zero(t, count)
}
