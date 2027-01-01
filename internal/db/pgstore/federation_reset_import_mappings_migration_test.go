package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// Upgrading schema 75 to 76 adds federation_reset_import_mappings so a spoke
// preserves import mappings across federation project resets.
func TestFederationResetImportMappingsMigrationUpgradesVersion75(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "reset_import_mappings_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Imported", Author: "worker"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source: "beads", ExternalID: "bd-1", ObjectType: "issue", ProjectID: project.ID, IssueID: &issue.ID,
	})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "worker", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, store.Close())

	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, config.Schema, "75")

	// Opening applies migration 76 and validates the canonical schema manifest.
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 1))
	var saved int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM reset_import_mappings_upgrade.federation_reset_import_mappings WHERE project_id=$1`, project.ID).Scan(&saved))
	require.Equal(t, 1, saved)
}
