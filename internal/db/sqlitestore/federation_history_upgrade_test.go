package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationHistoryUpgradeVersion62InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "before-history-upgrade")
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `DROP TABLE federation_history_events; DROP TABLE federation_history_transfers; UPDATE meta SET value='62' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	require.True(t, sqlitestore.UpgradesInPlace(62))
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	preserved, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, project.ID, preserved.ID)
	dbtest.RunFederationHistory(t, store)
}
