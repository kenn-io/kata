package jsonl

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestRelayWatermarkCutoverExport(t *testing.T) {
	for _, version := range []string{"56", "57"} {
		t.Run(version, func(t *testing.T) {
			ctx := t.Context()
			source, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "source.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = source.Close() })
			project, err := source.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			_, err = source.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Enabled: true})
			require.NoError(t, err)
			stamp := time.Date(2026, 5, 23, 1, 0, 0, 0, time.UTC)
			require.NoError(t, source.RecordFederationRelayPullSuccess(ctx, project.ID, stamp))
			if version == "56" {
				_, err = source.ExecContext(ctx, `ALTER TABLE federation_sync_status DROP COLUMN last_relay_pull_success_at`)
				require.NoError(t, err)
			}
			_, err = source.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='schema_version'`, version)
			require.NoError(t, err)
			var output bytes.Buffer
			require.NoError(t, exportForCutover(ctx, source, &output, ExportOptions{}))
			target, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "target.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = target.Close() })
			require.NoError(t, ImportWithOptions(ctx, &output, target, ImportOptions{PreserveIssueSyncBindingEnabled: true}))
			status, err := target.FederationSyncStatusByProject(ctx, project.ID)
			require.NoError(t, err)
			if version == "57" {
				require.NotNil(t, status.LastRelayPullSuccessAt)
				require.True(t, stamp.Equal(*status.LastRelayPullSuccessAt))
			} else {
				require.Nil(t, status.LastRelayPullSuccessAt)
			}
		})
	}
}
