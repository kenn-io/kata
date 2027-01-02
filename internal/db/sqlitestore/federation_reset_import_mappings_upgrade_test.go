package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Upgrading schema 78 to 79 adds federation_reset_import_mappings in place so
// a spoke preserves import mappings across federation project resets.
func TestFederationResetImportMappingsUpgradeVersion78InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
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
	stampSchemaVersion(ctx, t, store, 78)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 2, 1))
	var saved int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_reset_import_mappings WHERE project_id=?`, project.ID).Scan(&saved))
	require.Equal(t, 1, saved)
}
