package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// A quarantine recorded before the upgrade stays active, and the project can
// then hold a second one.
func TestQuarantineGroupsUpgradeVersion74InPlace(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	record := func(id int64) db.FederationQuarantine {
		t.Helper()
		row, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: id, LastEventID: id, EventUIDs: []string{"event"}, Error: "refused"})
		require.NoError(t, err)
		return row
	}
	kept := record(1)
	stampSchemaVersion(ctx, t, store, 74)
	require.NoError(t, store.Close())

	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	require.NotEqual(t, kept.ID, record(2).ID)
	rows, err := store.ActiveFederationQuarantinesByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
}
