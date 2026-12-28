package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// Contract: schema 63 upgrades to 64 by adding api_tokens.access, and every
// token minted before the upgrade keeps write access.
func TestAPITokenAccessMigrationUpgradesVersion63(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "api_token_access_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "63")
	_, err = admin.ExecContext(ctx, `INSERT INTO api_token_access_upgrade.api_tokens(token_hash,actor,name)
VALUES(encode(sha256('legacy-token'::bytea),'hex'),'automation','laptop')`)
	require.NoError(t, err)

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)
	token, err := upgraded.ResolveAPIToken(ctx, "legacy-token")
	require.NoError(t, err)
	assert.Equal(t, db.APITokenAccessWrite, token.Access)
}
