package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestSearchPunctuationMigrationUpgradesVersion65(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	tx, err := admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `CREATE SCHEMA path_search_upgrade; SET LOCAL search_path TO path_search_upgrade, pg_catalog, pg_temp;`+projectHubRelaySchema32)
	require.NoError(t, err)
	for _, migration := range pgstore.Migrations() {
		if migration.FromVersion >= 32 && migration.ToVersion <= 65 {
			_, err = tx.ExecContext(ctx, migration.SQL)
			require.NoError(t, err)
		}
	}
	_, err = tx.ExecContext(ctx, `
 INSERT INTO meta(key,value) VALUES('schema_version','65'),('instance_uid','00000000000000000000000009');
 INSERT INTO projects(uid,name) VALUES('00000000000000000000000001','example-project');
 INSERT INTO issues(uid,project_id,short_id,title,author) SELECT '00000000000000000000000002',id,'0002','auth/session.go','tester' FROM projects;
 INSERT INTO comments(uid,issue_id,author,body) SELECT '00000000000000000000000003',id,'tester','web/src/App.svelte' FROM issues;`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "path_search_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	defer func() { _ = upgraded.Close() }()
	p, err := upgraded.ProjectByName(ctx, "example-project")
	require.NoError(t, err)
	for query, field := range map[string]string{"session.go": "title", "App.svelte": "comments"} {
		hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		require.Equal(t, []string{field}, hits[0].MatchedIn)
	}
}
