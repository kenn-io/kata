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
	seedAccentedSearchDocuments(t, tx)
	require.NoError(t, tx.Commit())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "search_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	var version int
	require.NoError(t, upgraded.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version))
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.GreaterOrEqual(t, version, 74)
	p, err := upgraded.ProjectByName(ctx, "example-project")
	require.NoError(t, err)
	hits, err := upgraded.SearchFTSAny(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: "safari"})
	require.NoError(t, err)
	require.Empty(t, hits, "the migration must remove comment text from the issue search document")
	checkCommentIndex(t, admin)
	checkSearchFields(t, upgraded, p.ID)
	checkAccentedSearchBackfill(t, upgraded, p.UID)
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

func seedAccentedSearchDocuments(t *testing.T, tx *sql.Tx) {
	t.Helper()
	_, err := tx.ExecContext(t.Context(), `
 INSERT INTO issues(uid,project_id,short_id,title,author,body)
 SELECT '00000000000000000000000006',id,'0006','Café naïve','tester','' FROM projects;
 INSERT INTO issues(uid,project_id,short_id,title,author,body)
 SELECT '00000000000000000000000007',id,'0007','plain-body-task','tester','Résumé notes' FROM projects;
 INSERT INTO issues(uid,project_id,short_id,title,author,body)
 SELECT '00000000000000000000000008',id,'0008','plain-comment-task','tester','' FROM projects;
 INSERT INTO comments(uid,issue_id,author,body)
 SELECT '00000000000000000000000009',id,'tester','Crème brûlée' FROM issues WHERE short_id='0008';`)
	require.NoError(t, err)
}

func checkAccentedSearchBackfill(t *testing.T, upgraded *pgstore.Store, projectUID string) {
	t.Helper()
	ctx := t.Context()
	for query, wantUID := range map[string]string{
		"cafe":   "00000000000000000000000006",
		"resume": "00000000000000000000000007",
		"brulee": "00000000000000000000000008",
	} {
		snapshot, err := upgraded.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", ProjectUID: projectUID, Text: query})
		require.NoError(t, err, query)
		require.Len(t, snapshot.Issues, 1, query)
		require.Equal(t, wantUID, snapshot.Issues[0].UID, query)
	}
	references, err := upgraded.ReadUIReferences(ctx, db.UIReferencesQuery{ProjectUID: projectUID, Query: "cafe", Limit: 20})
	require.NoError(t, err)
	require.Len(t, references.Issues, 1)
	require.Equal(t, "00000000000000000000000006", references.Issues[0].UID)
}
