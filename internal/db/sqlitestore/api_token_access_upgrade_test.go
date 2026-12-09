package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: schema 60 upgrades to 61 in place by adding api_tokens.access, and
// every token minted before the upgrade keeps write access.
func TestAPITokenAccessUpgradeVersion60InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	_, _, err = d.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "legacy-token", Actor: "automation", AdminActor: db.BootstrapActor,
	})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `ALTER TABLE api_tokens DROP COLUMN access`)
	require.NoError(t, err)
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
	token, err := d.ResolveAPIToken(ctx, "legacy-token")
	require.NoError(t, err)
	require.Equal(t, db.APITokenAccessWrite, token.Access)
}
