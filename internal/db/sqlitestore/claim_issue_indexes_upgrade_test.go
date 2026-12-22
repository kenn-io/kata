package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestClaimIssueIndexesUpgradeVersion64InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	names := []string{"idx_issue_claims_issue", "idx_pending_claim_requests_issue"}
	definitions := func() []string {
		t.Helper()
		out := make([]string, len(names))
		for i, name := range names {
			require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name=?`, name).Scan(&out[i]))
		}
		return out
	}
	fresh := definitions()
	_, err = store.ExecContext(ctx, `DROP INDEX idx_issue_claims_issue; DROP INDEX idx_pending_claim_requests_issue; UPDATE meta SET value='64' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definitions())
}
