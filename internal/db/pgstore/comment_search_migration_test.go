package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestCommentSearchMigrationUpgradesVersion39(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	tx, err := admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, `CREATE SCHEMA search_upgrade; SET LOCAL search_path TO search_upgrade, pg_catalog, pg_temp;`+projectHubRelaySchema32)
	require.NoError(t, err)
	for _, migration := range pgstore.Migrations() {
		if migration.FromVersion >= 32 && migration.ToVersion <= 39 {
			_, err = tx.ExecContext(ctx, migration.SQL)
			require.NoError(t, err)
		}
	}
	_, err = tx.ExecContext(ctx, `
 INSERT INTO meta(key,value) VALUES('schema_version','39'),('instance_uid','00000000000000000000000009');
 INSERT INTO projects(uid,name) VALUES('00000000000000000000000001','example-project');
 INSERT INTO issues(uid,project_id,short_id,title,author) SELECT '00000000000000000000000002',id,'0002','auth/session.go','tester' FROM projects;
 INSERT INTO comments(uid,issue_id,author,body) SELECT '00000000000000000000000003',id,'tester','safari web/src/App.svelte' FROM issues;`)
	require.NoError(t, err)
	seedLargeSearchDocuments(t, tx)
	require.NoError(t, tx.Commit())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "search_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	p, err := upgraded.ProjectByName(ctx, "example-project")
	require.NoError(t, err)
	hits, err := upgraded.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: "safari"})
	require.NoError(t, err)
	require.Empty(t, hits, "the migration must remove comment text from the issue search document")
	checkCommentIndex(t, admin)
	checkSearchFields(t, upgraded, p.ID)
}

func checkSearchFields(t *testing.T, upgraded *pgstore.Store, projectID int64) {
	t.Helper()
	for query, field := range map[string]string{"session.go": "title", "App.svelte": "comments", "src/file.go": "body", "lib/file.go": "comments"} {
		hits, err := upgraded.SearchFTS(t.Context(), db.SearchFTSParams{ProjectID: projectID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		require.Equal(t, []string{field}, hits[0].MatchedIn, query)
	}
	_, err := upgraded.ExecContext(t.Context(), `UPDATE issues SET body = body || ' changed' WHERE short_id = '0004'`)
	require.NoError(t, err)
	_, err = upgraded.ExecContext(t.Context(), `UPDATE comments SET body = body || ' changed' WHERE uid = '00000000000000000000000005'`)
	require.NoError(t, err)
}

func checkCommentIndex(t *testing.T, admin *sql.DB) {
	t.Helper()
	var indexDefinition string
	require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT indexdef FROM pg_indexes WHERE schemaname='search_upgrade' AND indexname='idx_comments_search'`).Scan(&indexDefinition))
	require.Contains(t, indexDefinition, "USING gin (tsv)")
}

// seedLargeSearchDocuments adds text whose paths fit PostgreSQL's 1 MB search
// vector limit whole, but not once their parts are indexed too.
func seedLargeSearchDocuments(t *testing.T, tx *sql.Tx) {
	t.Helper()
	_, err := tx.ExecContext(t.Context(), `
 INSERT INTO issues(uid,project_id,short_id,title,author,body)
 SELECT '00000000000000000000000004',id,'0004','paths','tester',
   (SELECT string_agg('src/' || repeat('a',1400) || n || '.go', E'\n') || E'\nsrc/file.go' FROM generate_series(100,599) n) FROM projects;
 INSERT INTO comments(uid,issue_id,author,body)
 SELECT '00000000000000000000000005',id,'tester',
   (SELECT string_agg('lib/' || repeat('a',1400) || n || '.go', E'\n') || E'\nlib/file.go' FROM generate_series(100,599) n) FROM issues WHERE short_id='0002';`)
	require.NoError(t, err)
}
