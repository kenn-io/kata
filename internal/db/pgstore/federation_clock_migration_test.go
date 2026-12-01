package pgstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationClockRecoveryMigration(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "clock_recovery_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "migration-project")
	require.NoError(t, err)
	_, before, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, `ALTER TABLE clock_recovery_upgrade.events DROP COLUMN hlc_excluded`)
	require.NoError(t, err)
	if db.CurrentSchemaVersion() >= 59 {
		_, err = admin.ExecContext(ctx, `ALTER TABLE clock_recovery_upgrade.pending_claim_requests DROP COLUMN accepted_upstream`)
		require.NoError(t, err)
		_, err = admin.ExecContext(ctx, `ALTER TABLE clock_recovery_upgrade.pending_claim_requests DROP COLUMN retry_delay_ms`)
		require.NoError(t, err)
	}
	_, err = admin.ExecContext(ctx, `UPDATE clock_recovery_upgrade.meta SET value='57' WHERE key='schema_version'`)
	require.NoError(t, err)
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	latest, err := db.LatestEventHLC(ctx, store)
	require.NoError(t, err)
	require.Equal(t, before.HLCPhysicalMS, latest.PhysicalMS)
}
