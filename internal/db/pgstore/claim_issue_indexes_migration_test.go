package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

func TestClaimIssueIndexesMigrationUpgradesVersion64(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	pgstore.ParallelTestSlot(t)
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	config := pgstore.Config{Schema: "claim_issue_indexes_upgrade", SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Claimed", Author: "worker"})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issue.UID, ClaimKind: "hard",
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "worker", ClientKind: "cli"},
	})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	stampSchemaVersion(ctx, t, admin, config.Schema, "64")

	// Opening validates the migrated schema against the canonical indexes.
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	version, err := store.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	_, err = store.PurgeIssue(ctx, issue.ID, "worker", nil)
	require.NoError(t, err)
	claims, err := store.CountLiveClaims(ctx, project.ID)
	require.NoError(t, err)
	require.Zero(t, claims)
}
