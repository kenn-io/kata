package sqlitestore_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestLinkHistoryIndexesUpgradeVersion65InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	names := []string{"idx_events_link_history", "idx_events_link_documents"}
	definitions := func() []string {
		t.Helper()
		out := make([]string, len(names))
		for i, name := range names {
			require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name=?`, name).Scan(&out[i]))
		}
		return out
	}
	fresh := definitions()
	require.True(t, strings.HasSuffix(fresh[0], "WHERE type IN ('"+strings.Join(db.FederationLinkAffectingEventTypes(), "','")+"')"), fresh[0])
	stampSchemaVersion(ctx, t, store, 65)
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
