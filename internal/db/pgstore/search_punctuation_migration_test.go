package pgstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
)

func TestSearchPunctuationMigrationUpgradesVersion65(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, _, tx := prepareSearchMigration(t, 65)
	_, err := tx.ExecContext(ctx, `
 INSERT INTO meta(key,value) VALUES('schema_version','65'),('instance_uid','00000000000000000000000009');
 INSERT INTO projects(uid,name) VALUES('00000000000000000000000001','example-project');
 INSERT INTO issues(uid,project_id,short_id,title,author) SELECT '00000000000000000000000002',id,'0002','auth/session.go','tester' FROM projects;
 INSERT INTO comments(uid,issue_id,author,body) SELECT '00000000000000000000000003',id,'tester','web/src/App.svelte' FROM issues;`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: "search_upgrade", SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	defer func() { _ = upgraded.Close() }()
	p, err := upgraded.ProjectByName(ctx, "example-project")
	require.NoError(t, err)
	for query, field := range map[string]string{"session": "title", "session.go": "title", "App.svelte": "comments"} {
		hits, err := upgraded.SearchFTS(ctx, db.SearchFTSParams{ProjectID: p.ID, Query: query})
		require.NoError(t, err)
		require.Len(t, hits, 1, query)
		require.Equal(t, []string{field}, hits[0].MatchedIn)
	}
}
