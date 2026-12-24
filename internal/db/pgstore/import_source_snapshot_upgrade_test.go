package pgstore_test

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestImportSourceSnapshotMigrationUpgradesVersion65(t *testing.T) {
	testImportSourceSnapshotUpgrade(t, "github:example", 65)
}

func TestImportSourceSnapshotMigrationUpgradesVersion66(t *testing.T) {
	testImportSourceSnapshotUpgrade(t, "linear:example", 66)
}

func testImportSourceSnapshotUpgrade(t *testing.T, source string, versionBefore int) {
	t.Helper()
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "source_snapshot_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "upgrade")
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	batch := db.ImportBatchParams{ProjectID: project.ID, Actor: "sync", Source: source, Items: []db.ImportItem{
		{Author: "worker", ExternalID: "created", Title: "Created", Status: "open", Owner: new("first"), CreatedAt: at, UpdatedAt: at},
		{Author: "worker", ExternalID: "updated", Title: "Updated", Status: "open", CreatedAt: at, UpdatedAt: at},
		{Author: "worker", ExternalID: "local", Title: "Local", Status: "open", CreatedAt: at, UpdatedAt: at},
	}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	for _, item := range batch.Items[1:] {
		m, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", item.ExternalID)
		require.NoError(t, err)
		_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: *m.IssueID, Actor: "worker"})
		require.NoError(t, err)
	}
	batch.Items = batch.Items[1:2]
	batch.Items[0].Owner = new("second")
	batch.Items[0].UpdatedAt = at.Add(time.Hour)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	if versionBefore == 66 {
		_, err = admin.ExecContext(ctx, "UPDATE source_snapshot_upgrade.import_mappings SET source_snapshot = NULL")
		require.NoError(t, err)
	}
	stampSchemaVersion(ctx, t, admin, config.Schema, strconv.Itoa(versionBefore))

	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	for id, want := range map[string]*db.SourceSnapshot{"created": {Assignee: new("first")}, "updated": {Assignee: new("second")}, "local": nil} {
		mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", id)
		require.NoError(t, err)
		require.Equal(t, want, mapping.SourceSnapshot, id)
	}
}
