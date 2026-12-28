package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func dropSchema61CronAccessTables(ctx context.Context, t *testing.T, admin *sql.DB, schema string) {
	t.Helper()
	_, err := admin.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s.cron_access_teams, %s.cron_access_policies`, schema, schema)) // #nosec G201 -- schema is a fixed test identifier.
	require.NoError(t, err)
}

func cronAccessSchemaShape(ctx context.Context, t *testing.T, admin *sql.DB, schema string) []string {
	t.Helper()
	rows, err := admin.QueryContext(ctx, `SELECT value FROM (
 SELECT 'constraint:' || c.relname || ':' || con.conname || ':' || replace(pg_get_constraintdef(con.oid,true),$1||'.','') AS value FROM pg_constraint con JOIN pg_class c ON c.oid=con.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1
 UNION ALL SELECT 'index:' || tablename || ':' || indexname || ':' || replace(indexdef,$1||'.','') FROM pg_indexes WHERE schemaname=$1
 UNION ALL SELECT 'column:' || table_name || ':' || column_name || ':' || ordinal_position || ':' || udt_name || ':' || is_nullable || ':' || is_identity || ':' || replace(COALESCE(column_default,''),$1||'.','') FROM information_schema.columns WHERE table_schema=$1
 ) shapes WHERE value ~ '^(column|constraint|index):cron_access_(policies|teams):'
 ORDER BY value`, schema)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var values []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	return values
}

func TestCronAccessTablesMigrationMatchesFreshSchema(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "cron_access_upgrade"
	source, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	require.NoError(t, source.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, schema, "60")

	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion(), version)

	policy, err := upgraded.CronAccessPolicy(ctx, project.UID)
	require.NoError(t, err)
	assert.Equal(t, "any", policy.Define.Mode)
	assert.Equal(t, "any", policy.Observe.Mode)

	fresh, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "cron_access_fresh", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })

	freshShape := cronAccessSchemaShape(ctx, t, admin, "cron_access_fresh")
	require.NotEmpty(t, freshShape)
	assert.Equal(t, freshShape, cronAccessSchemaShape(ctx, t, admin, schema), "migrated and fresh schemas must agree")
}
