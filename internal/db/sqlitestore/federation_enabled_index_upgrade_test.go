package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationEnabledIndexUpgradeVersion70InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var fresh string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='idx_events_federation_enabled'`).Scan(&fresh))
	stampSchemaVersion(ctx, t, store, 70)
	require.NoError(t, store.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	var upgraded string
	require.NoError(t, store.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE name='idx_events_federation_enabled'`).Scan(&upgraded))
	require.Equal(t, fresh, upgraded)
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"project.federation_enabled"}, Limit: 1})
	require.NoError(t, err)
	require.Empty(t, events)
}
