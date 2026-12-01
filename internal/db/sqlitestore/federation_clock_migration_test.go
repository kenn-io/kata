package sqlitestore_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationClockRecoveryMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "migration-project")
	require.NoError(t, err)
	_, before, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `DROP INDEX idx_events_eligible_hlc`)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `ALTER TABLE events DROP COLUMN hlc_excluded`)
	require.NoError(t, err)
	if db.CurrentSchemaVersion() >= 59 {
		_, err = store.ExecContext(ctx, `ALTER TABLE pending_claim_requests DROP COLUMN accepted_upstream`)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `ALTER TABLE pending_claim_requests DROP COLUMN retry_delay_ms`)
		require.NoError(t, err)
	}
	_, err = store.ExecContext(ctx, `UPDATE meta SET value='57' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, sqlitestore.UpgradeInPlace(ctx, path))
	store, err = sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	latest, err := db.LatestEventHLC(ctx, store)
	require.NoError(t, err)
	require.Equal(t, before.HLCPhysicalMS, latest.PhysicalMS)
}
