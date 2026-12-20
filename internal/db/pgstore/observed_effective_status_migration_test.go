package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestObservedEffectiveStatusMigrationUpgradesVersion63(t *testing.T) {
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "effective_status_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Existing task", Author: "worker"})
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: "notion:example", ExternalID: "page-1", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	freshFingerprint := columnFingerprint(ctx, t, admin, schema)
	stampSchemaVersion(ctx, t, admin, schema, "63")
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.Equal(t, freshFingerprint, columnFingerprint(ctx, t, admin, schema))
	var previousColumn string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT column_name FROM information_schema.columns
WHERE table_schema=$1 AND table_name='import_mappings' AND ordinal_position <
 (SELECT ordinal_position FROM information_schema.columns WHERE table_schema=$1 AND table_name='import_mappings' AND column_name='observed_effective_status')
ORDER BY ordinal_position DESC LIMIT 1`, schema).Scan(&previousColumn))
	require.Equal(t, "remote_locator", previousColumn)
	retained, err := upgraded.ImportMappingBySource(ctx, project.ID, mapping.Source, mapping.ObjectType, mapping.ExternalID)
	require.NoError(t, err)
	require.Equal(t, mapping.ID, retained.ID)
	require.Equal(t, mapping.IssueID, retained.IssueID)
	var effective sql.NullString
	require.NoError(t, upgraded.QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&effective))
	require.False(t, effective.Valid)
}
