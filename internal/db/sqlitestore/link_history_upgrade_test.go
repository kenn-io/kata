package sqlitestore_test

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestLinkChangesIndexReplacesLinkHistoryInPlace(t *testing.T) {
	for _, from := range []int{69, 74} {
		t.Run(strconv.Itoa(from), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "kata.db")
			store, err := sqlitestore.Open(ctx, path)
			require.NoError(t, err)
			definition := func() string {
				t.Helper()
				var sql string
				require.NoError(t, store.QueryRowContext(ctx, `SELECT group_concat(sql) FROM sqlite_master WHERE name LIKE 'idx_events_link%'`).Scan(&sql))
				return sql
			}
			fresh := definition()
			stampSchemaVersion(ctx, t, store, from)
			require.NoError(t, store.Close())

			require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
			store, err = sqlitestore.Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			version, err := store.SchemaVersion(ctx)
			require.NoError(t, err)
			require.Equal(t, db.CurrentSchemaVersion(), version)
			require.Equal(t, fresh, definition())
		})
	}
}
