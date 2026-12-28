package crontest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// An owner restore drops the row of a workflow whose winning retained revision
// no store can represent, but keeps the event. The catalog must still report
// that workflow as held, so a whole-project export cannot silently omit it,
// while tombstoned and superseded unsupported history stays out of the way.
func checkRestoredUnsupportedWorkflowCatalog(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "first", Kind: "command", Command: "true"}}}
	type edit struct {
		deleted     bool
		unsupported bool
	}
	type restored struct {
		target   db.Storage
		project  db.Project
		workflow db.CronWorkflow
		events   []string
	}
	// restore builds the workflow through ordinary writes, rewrites the chosen
	// retained events to the unrepresentable `null` document, and replays the
	// export as a full owner restore.
	restore := func(t *testing.T, name string, edits []edit, extra func(records []db.ImportRecord, events []string) []db.ImportRecord) restored {
		ctx := t.Context()
		project, err := source.CreateProject(ctx, name)
		require.NoError(t, err)
		workflow, _, err := source.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Restored", Actor: "worker", Definition: definition})
		require.NoError(t, err)
		events := []string{workflow.DefinitionEventUID}
		unsupported := map[string]bool{}
		for _, step := range edits {
			workflow, _, err = source.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, ExpectedEventUID: workflow.DefinitionEventUID, Name: "Restored", Actor: "worker", Definition: definition, Deleted: step.deleted})
			require.NoError(t, err)
			events = append(events, workflow.DefinitionEventUID)
			unsupported[workflow.DefinitionEventUID] = step.unsupported
		}
		records, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
		require.NoError(t, err)
		for i, record := range records {
			event, ok := record.(*db.EventExport)
			if !ok || !unsupported[event.UID] {
				continue
			}
			changed := *event
			var body db.CronDefinitionEvent
			require.NoError(t, json.Unmarshal(event.Payload, &body))
			body.Definition = []byte(`null`)
			changed.Payload, err = json.Marshal(body)
			require.NoError(t, err)
			records[i] = &changed
		}
		if extra != nil {
			records = extra(records, events)
		}
		target := backend.Open(t)
		t.Cleanup(func() { require.NoError(t, target.Close()) })
		require.NoError(t, target.ImportReplay(ctx, records, db.ImportOptions{RecomputeEventContentHash: true}))
		restoredProject, err := target.ProjectByUID(ctx, project.UID)
		require.NoError(t, err)
		return restored{target: target, project: restoredProject, workflow: workflow, events: events}
	}
	requireCatalog := func(t *testing.T, r restored, live, includeDeleted []string) {
		t.Helper()
		for _, tc := range []struct {
			deleted bool
			held    []string
		}{{false, live}, {true, includeDeleted}} {
			catalog, err := r.target.ListCronWorkflowCatalog(t.Context(), db.CronList{ProjectID: r.project.ID, IncludeDeleted: tc.deleted})
			require.NoError(t, err)
			if len(tc.held) == 0 {
				require.Empty(t, catalog.HeldUIDs, "include deleted %t", tc.deleted)
			} else {
				require.Equal(t, tc.held, catalog.HeldUIDs, "include deleted %t", tc.deleted)
			}
			listed, err := r.target.ListCronWorkflows(t.Context(), db.CronList{ProjectID: r.project.ID, IncludeDeleted: tc.deleted})
			require.NoError(t, err)
			require.Equal(t, listed, catalog.Workflows, "the catalog lists exactly what ListCronWorkflows lists")
		}
	}
	requireNoRow := func(t *testing.T, r restored) {
		t.Helper()
		_, err := r.target.CronWorkflow(t.Context(), r.project.ID, r.workflow.UID)
		require.ErrorIs(t, err, db.ErrNotFound, "owner restore keeps no row for an unrepresentable winner")
		retained, err := r.target.EventsByUIDs(t.Context(), r.project.ID, r.events[len(r.events)-1:])
		require.NoError(t, err)
		require.Len(t, retained, 1, "the unrepresentable winner stays retained")
	}

	t.Run("live null edit", func(t *testing.T) {
		r := restore(t, "null-edit-project", []edit{{unsupported: true}}, nil)
		requireNoRow(t, r)
		requireCatalog(t, r, []string{r.workflow.UID}, []string{r.workflow.UID})
		q := r.target.(interface {
			BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
		})
		tx, err := q.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = crondb.CronDefinitionSnapshots(t.Context(), tx, r.project)
		require.NoError(t, tx.Rollback())
		require.Error(t, err, "federation snapshots still refuse the retained evidence")
	})
	t.Run("null tombstone", func(t *testing.T) {
		r := restore(t, "tombstone-project", []edit{{deleted: true, unsupported: true}}, nil)
		requireNoRow(t, r)
		requireCatalog(t, r, nil, []string{r.workflow.UID})
	})
	t.Run("superseded null edit", func(t *testing.T) {
		r := restore(t, "superseded-project", []edit{{unsupported: true}, {}}, nil)
		requireCatalog(t, r, nil, nil)
		// Without a row, the newer supported event still supersedes the edit.
		_, err := r.target.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(t.Context(), `DELETE FROM cron_workflows WHERE uid=$1`, r.workflow.UID)
		require.NoError(t, err)
		requireCatalog(t, r, nil, nil)
	})
	t.Run("tied snapshot", func(t *testing.T) {
		// A normalized snapshot of the same revision ties with the unsupported
		// original, which wins the tie as it does in owner restore.
		r := restore(t, "tied-project", []edit{{unsupported: true}}, func(records []db.ImportRecord, events []string) []db.ImportRecord {
			var original *db.EventExport
			var maxID int64
			for _, record := range records {
				if event, ok := record.(*db.EventExport); ok {
					maxID = max(maxID, event.ID)
					if event.UID == events[len(events)-1] {
						original = event
					}
				}
			}
			require.NotNil(t, original)
			snapshot := *original
			snapshot.ID = maxID + 1
			var err error
			snapshot.UID, err = uid.New()
			require.NoError(t, err)
			snapshot.Type = "cron.workflow.snapshot"
			snapshot.HLCPhysicalMS = original.HLCPhysicalMS + 1
			var body db.CronDefinitionEvent
			require.NoError(t, json.Unmarshal(original.Payload, &body))
			body.DefinitionEventUID = original.UID
			body.DefinitionHLC = &db.CronDefinitionHLC{Version: 1, PhysicalMS: original.HLCPhysicalMS, Counter: original.HLCCounter, OriginInstanceUID: original.OriginInstanceUID}
			body.Definition, err = json.Marshal(definition)
			require.NoError(t, err)
			snapshot.Payload, err = json.Marshal(body)
			require.NoError(t, err)
			return append(records, &snapshot)
		})
		requireNoRow(t, r)
		requireCatalog(t, r, []string{r.workflow.UID}, []string{r.workflow.UID})
	})
	return nil
}
