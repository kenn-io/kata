package pgstore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestImportSourceSnapshotMigrationUpgradesVersion65(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "source_snapshot_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "upgrade")
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	batch := db.ImportBatchParams{ProjectID: project.ID, Actor: "sync", Source: "linear:example", Items: []db.ImportItem{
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
	stampSchemaVersion(ctx, t, admin, config.Schema, "65")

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
