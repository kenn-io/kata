package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestLinkHistoryIndexUpgradesVersion69InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	definition := func() string {
		t.Helper()
		var sql string
		require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='idx_events_link_history'`).Scan(&sql))
		return sql
	}
	fresh := definition()
	stampSchemaVersion(ctx, t, store, 69)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, fresh, definition())
}
