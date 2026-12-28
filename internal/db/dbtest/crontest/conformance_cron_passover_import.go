package crontest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

// Backup restore preserves whole cutoff attribution and malformed blocking.
func checkCronPassoverImport(t *testing.T, _ db.Storage, b dbtest.Backend) error {
	for _, malformed := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid", true: "malformed"}[malformed], func(t *testing.T) {
			ctx := t.Context()
			source := b.Open(t)
			t.Cleanup(func() { require.NoError(t, source.Close()) })
			project, parent, job, progress := dbtest.RecurringFixture(t, source, "all")
			cutoff := progress.Anchor.Add(3 * time.Hour)
			paused := progress.Anchor.Add(time.Hour)
			value, err := json.Marshal(db.CronPassover{Version: 1, Through: cutoff, By: "root-operator", PausedAt: &paused})
			require.NoError(t, err)
			if malformed {
				value = jsontext.Value(`{"version":1,"through":null,"by":"root-operator"}`)
			}
			dbtest.SeedPassover(t, source, project.ID, map[string]jsontext.Value{db.CronPassoverMetadataKey: value})
			records, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			restored := b.Open(t)
			t.Cleanup(func() { require.NoError(t, restored.Close()) })
			require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{}))
			target, err := restored.ProjectByUID(ctx, project.UID)
			require.NoError(t, err)
			var metadata map[string]jsontext.Value
			require.NoError(t, json.Unmarshal([]byte(target.Metadata), &metadata))
			require.JSONEq(t, string(value), string(metadata[db.CronPassoverMetadataKey]), "all attribution survives")
			read, err := restored.CronJobControlRead(ctx, target.ID, job.UID)
			require.NoError(t, err)
			require.NotNil(t, read.Passover)
			require.Equal(t, malformed, read.Passover.Invalid)
			out, err := restored.DispatchRecurringCron(ctx, db.DispatchRecurringCronIn{ProjectID: target.ID, JobUID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Now: cutoff})
			if malformed {
				require.ErrorIs(t, err, cron.ErrInvalid)
				require.Empty(t, out.Events)
			} else {
				require.NoError(t, err)
				require.Len(t, out.Events, 1, "restored cutoff clamps without children")
				restoredParent, err := restored.IssueByUID(ctx, parent.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, cutoff, fixtureProgress(t, restored, restoredParent.ID, job.UID).Through)
			}
		})
	}
	return nil
}
