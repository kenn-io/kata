package importtest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A retained original can expose a projection normalized by an older release.
func checkArgvProjectionRepair(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, workflow := dbtest.NativeFederationDefinitions(t, store, project)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	var payload string
	require.NoError(t, q.QueryRowContext(ctx, `SELECT payload FROM events WHERE uid=$1`, workflow.DefinitionEventUID).Scan(&payload))
	var body db.CronDefinitionEvent
	require.NoError(t, json.Unmarshal([]byte(payload), &body))
	body.Definition = []byte(`{"version":1,"steps":[null]}`)
	held, err := json.Marshal(body)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, string(held), workflow.DefinitionEventUID)
	require.NoError(t, err)
	id, err := uid.New()
	require.NoError(t, err)
	_, err = store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: id, WorkflowUID: &workflow.UID, WorkflowDefinitionEventUID: &workflow.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
	require.ErrorIs(t, err, cron.ErrInvalid, "retained held original must override normalized projection")
	var origin string
	var physical int64
	var counter int64
	require.NoError(t, q.QueryRowContext(ctx, `SELECT origin_instance_uid,hlc_physical_ms,hlc_counter FROM events WHERE uid=$1`, workflow.DefinitionEventUID).Scan(&origin, &physical, &counter))
	projection := db.FoldEvents([]db.FoldEvent{{UID: workflow.DefinitionEventUID, ProjectUID: project.UID, OriginInstanceUID: origin, HLCPhysicalMS: physical, HLCCounter: counter, Type: "cron.workflow.created", Payload: held}})
	materialize := func() {
		tx, err := q.BeginTx(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, crondb.MaterializeCronDefinitions(ctx, tx, project.ID, project.UID, projection, crondb.NewCronReplayValidator(tx, backend.Name == "postgres")))
		require.NoError(t, tx.Commit())
	}
	var raw string
	var revision int64
	materialize()
	require.NoError(t, q.QueryRowContext(ctx, `SELECT definition_json,revision FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&raw, &revision))
	require.JSONEq(t, string(body.Definition), raw)
	materialize()
	var repeatRevision int64
	require.NoError(t, q.QueryRowContext(ctx, `SELECT revision FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&repeatRevision))
	require.Equal(t, revision, repeatRevision)
	// An equal-revision null kind must also repair a normalized row.
	body.Definition = []byte(`{"version":1,"steps":[{"kind":null}]}`)
	held, err = json.Marshal(body)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, string(held), workflow.DefinitionEventUID)
	require.NoError(t, err)
	healthyOriginal, err := json.Marshal(workflow.Definition)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, string(healthyOriginal), workflow.UID)
	require.NoError(t, err)
	projection = db.FoldEvents([]db.FoldEvent{{UID: workflow.DefinitionEventUID, ProjectUID: project.UID, OriginInstanceUID: origin, HLCPhysicalMS: physical, HLCCounter: counter, Type: "cron.workflow.created", Payload: held}})
	materialize()
	require.NoError(t, q.QueryRowContext(ctx, `SELECT definition_json,revision FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&raw, &revision))
	require.JSONEq(t, string(body.Definition), raw)
	// A retained older held event must not replace a newer healthy row.
	newerClock := workflow.DefinitionHLC
	newerClock.PhysicalMS++
	clockJSON, err := json.Marshal(newerClock)
	require.NoError(t, err)
	newerEvent, err := uid.New()
	require.NoError(t, err)
	healthy, err := json.Marshal(workflow.Definition)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE cron_workflows SET definition_json=$1,definition_hlc_json=$2,definition_event_uid=$3 WHERE uid=$4`, string(healthy), string(clockJSON), newerEvent, workflow.UID)
	require.NoError(t, err)
	materialize()
	require.NoError(t, q.QueryRowContext(ctx, `SELECT definition_json,revision FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&raw, &repeatRevision))
	require.JSONEq(t, string(healthy), raw)
	require.Equal(t, revision, repeatRevision)
	// Keep identity evidence for a compacted job while its current revision advances.
	priorID, err := uid.New()
	require.NoError(t, err)
	prior := db.ObserveCronRun{ProjectID: project.ID, UID: priorID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "succeeded", Summary: cron.Summary{Version: 1}}
	_, err = store.ObserveCronRun(ctx, prior)
	require.NoError(t, err)
	currentJob := job.Definition
	currentJob.Action.WorkflowUID = ""
	currentJob.Action.Prompt = "Review"
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: "Updated", Actor: "worker", Definition: currentJob})
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, job.DefinitionEventUID)
	require.NoError(t, err)
	fresh := prior
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.Status = "running"
	_, err = store.ObserveCronRun(ctx, fresh)
	require.ErrorIs(t, err, cron.ErrInvalid, "compacted job identity does not establish its workflow")
	fresh.Status = "succeeded"
	_, err = store.ObserveCronRun(ctx, fresh)
	require.NoError(t, err)
	return nil
}

// Full owner restore must choose a supported winner after an intermediate held edit.
func checkArgvOwnerRestoreSupportedWinner(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "first", Kind: "command", Command: "true"}}}
	original, _, err := source.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Original", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	oldRecords, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	var oldRow *db.CronWorkflowExport
	for _, record := range oldRecords {
		if row, ok := record.(*db.CronWorkflowExport); ok && row.UID == original.UID {
			oldRow = row
		}
	}
	require.NotNil(t, oldRow)
	heldEdit, _, err := source.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: original.UID, ExpectedEventUID: original.DefinitionEventUID, Name: "Intermediate", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	currentEvent := heldEdit.DefinitionEventUID
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "update", true: "deletion"}[deleted], func(t *testing.T) {
			winner, _, err := source.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: original.UID, ExpectedEventUID: currentEvent, Name: "Winner", Actor: "worker", Definition: definition, Deleted: deleted})
			require.NoError(t, err)
			currentEvent = winner.DefinitionEventUID
			records, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			for i, record := range records {
				switch value := record.(type) {
				case *db.CronWorkflowExport:
					if value.UID == original.UID {
						records[i] = oldRow
					}
				case *db.EventExport:
					if value.UID == heldEdit.DefinitionEventUID {
						copyEvent := *value
						var body db.CronDefinitionEvent
						require.NoError(t, json.Unmarshal(value.Payload, &body))
						body.Definition = []byte(`{"version":1,"steps":[{"kind":"argv"}]}`)
						copyEvent.Payload, err = json.Marshal(body)
						require.NoError(t, err)
						records[i] = &copyEvent
					}
				}
			}
			target := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, target.Close()) })
			require.NoError(t, target.ImportReplay(ctx, records, db.ImportOptions{RecomputeEventContentHash: true}))
			restoredProject, err := target.ProjectByUID(ctx, project.UID)
			require.NoError(t, err)
			got, err := target.CronWorkflow(ctx, restoredProject.ID, original.UID)
			require.NoError(t, err)
			require.Equal(t, winner.DefinitionEventUID, got.DefinitionEventUID)
			require.Equal(t, "Winner", got.Name)
			require.Equal(t, deleted, got.DeletedAt != nil)
		})
	}
	return nil
}

// Job-only running evidence and new jobs must use the effective raw workflow,
// including when an older projection normalized an unsupported retained event.
func checkArgvJobWorkflowAdmission(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	t.Run("historical run admission", func(t *testing.T) {
		project, err := source.CreateProject(t.Context(), "held-project")
		require.NoError(t, err)
		job, workflow := dbtest.NativeFederationDefinitions(t, source, project)
		runningUID, err := uid.New()
		require.NoError(t, err)
		running := db.ObserveCronRun{ProjectID: project.ID, UID: runningUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}}
		_, err = source.ObserveCronRun(t.Context(), running)
		require.NoError(t, err)
		q := source.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
			QueryRowContext(context.Context, string, ...any) *sql.Row
		})
		oldWorkflowEvent := workflow.DefinitionEventUID
		workflow, _, err = source.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, ExpectedEventUID: oldWorkflowEvent, Name: "Edited workflow", Actor: "worker", Definition: workflow.Definition})
		require.NoError(t, err)
		var oldPayload string
		require.NoError(t, q.QueryRowContext(t.Context(), `SELECT payload FROM events WHERE uid=$1`, oldWorkflowEvent).Scan(&oldPayload))
		historical := running
		historical.WorkflowUID, historical.WorkflowDefinitionEventUID = &workflow.UID, &oldWorkflowEvent
		historical.UID, err = uid.New()
		require.NoError(t, err)
		_, err = source.ObserveCronRun(t.Context(), historical)
		require.NoError(t, err, "a known supported historical workflow remains admissible")
		var oldBody db.CronDefinitionEvent
		require.NoError(t, json.Unmarshal([]byte(oldPayload), &oldBody))
		oldBody.Definition = []byte(`{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`)
		heldPayload, err := json.Marshal(oldBody)
		require.NoError(t, err)
		_, err = q.ExecContext(t.Context(), `UPDATE events SET payload=$1 WHERE uid=$2`, string(heldPayload), oldWorkflowEvent)
		require.NoError(t, err)
		historical.UID, err = uid.New()
		require.NoError(t, err)
		_, err = source.ObserveCronRun(t.Context(), historical)
		require.ErrorIs(t, err, cron.ErrInvalid, "the exact historical workflow document must be supported")
		historical.UID, err = uid.New()
		require.NoError(t, err)
		historical.Status = "succeeded"
		_, err = source.ObserveCronRun(t.Context(), historical)
		require.NoError(t, err, "terminal evidence can cite the exact held historical revision")
		_, err = q.ExecContext(t.Context(), `UPDATE events SET payload=$1 WHERE uid=$2`, oldPayload, oldWorkflowEvent)
		require.NoError(t, err)
		for _, document := range []string{`{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`, `{"version":1,"steps":null}`} {
			_, err = q.ExecContext(t.Context(), `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, document, workflow.UID)
			require.NoError(t, err)
			fresh := running
			fresh.UID, err = uid.New()
			require.NoError(t, err)
			_, err = source.ObserveCronRun(t.Context(), fresh)
			require.ErrorIs(t, err, cron.ErrInvalid, "a fresh running job cannot use its held workflow")
		}
		running.Status, running.ExpectedRevision = "succeeded", 1
		_, err = source.ObserveCronRun(t.Context(), running)
		require.NoError(t, err, "an existing run can finish after its workflow is held")
	})
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, workflow := dbtest.NativeFederationDefinitions(t, source, project)
	records, err := dbtest.CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	for _, state := range []string{"missing after restore", "held projection", "retained raw"} {
		t.Run(state, func(t *testing.T) {
			fixture := append([]db.ImportRecord(nil), records...)
			if state == "missing after restore" {
				for i, record := range fixture {
					if event, ok := record.(*db.EventExport); ok && event.UID == workflow.DefinitionEventUID {
						copyEvent := *event
						var body db.CronDefinitionEvent
						require.NoError(t, json.Unmarshal(event.Payload, &body))
						body.Definition = []byte(`null`)
						copyEvent.Payload, err = json.Marshal(body)
						require.NoError(t, err)
						fixture[i] = &copyEvent
					}
				}
			}
			target := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, target.Close()) })
			require.NoError(t, target.ImportReplay(ctx, fixture, db.ImportOptions{RecomputeEventContentHash: true}))
			p, err := target.ProjectByUID(ctx, project.UID)
			require.NoError(t, err)
			q := target.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			if state == "missing after restore" {
				var count int
				require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&count))
				require.Zero(t, count, "unrepresentable retained workflow has no projection")
			}
			if state == "held projection" {
				_, err = q.ExecContext(ctx, `UPDATE cron_workflows SET definition_json=$1 WHERE uid=$2`, `{"version":1,"steps":[null]}`, workflow.UID)
				require.NoError(t, err)
			}
			if state == "retained raw" {
				var payload string
				require.NoError(t, q.QueryRowContext(ctx, `SELECT payload FROM events WHERE uid=$1`, workflow.DefinitionEventUID).Scan(&payload))
				var body db.CronDefinitionEvent
				require.NoError(t, json.Unmarshal([]byte(payload), &body))
				body.Definition = []byte(`{"version":1,"steps":[null]}`)
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				_, err = q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, string(raw), workflow.DefinitionEventUID)
				require.NoError(t, err)
				_, _, err = target.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "New job", Actor: "worker", Definition: job.Definition})
				assert.ErrorIs(t, err, cron.ErrInvalid, "new jobs must reject the retained unsupported workflow")
			}
			runUID, err := uid.New()
			require.NoError(t, err)
			_, err = target.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: p.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}})
			require.ErrorIs(t, err, cron.ErrInvalid, "new job-only running evidence must reject %s workflow", state)
		})
	}
	return nil
}

// Held snapshots fence their exact workflow revision, with or without the original event.
func checkArgvSnapshotHeldRevision(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job, workflow := dbtest.NativeFederationDefinitions(t, store, project)
	historicalWorkflowEvent := workflow.DefinitionEventUID
	historicalClock := workflow.DefinitionHLC
	workflow, _, err = store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, ExpectedEventUID: historicalWorkflowEvent, Name: "Edited workflow", Actor: "worker", Definition: workflow.Definition})
	require.NoError(t, err)
	sibling, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Sibling", Actor: "worker", Definition: workflow.Definition})
	require.NoError(t, err)

	t.Run("original and held snapshot owner replay", func(t *testing.T) {
		ctx := t.Context()
		records, err := dbtest.CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
		require.NoError(t, err)
		var original *db.EventExport
		var maxID int64
		for _, record := range records {
			if event, ok := record.(*db.EventExport); ok {
				if event.ID > maxID {
					maxID = event.ID
				}
				if event.UID == historicalWorkflowEvent {
					original = event
				}
			}
		}
		require.NotNil(t, original)
		// Keep the exported original and newer winner; the snapshot has its own
		// envelope and hash but cites the original definition identity and clock.
		snapshot := *original
		snapshot.ID = maxID + 1
		snapshot.UID, err = uid.New()
		require.NoError(t, err)
		snapshot.Type = "cron.workflow.snapshot"
		snapshot.HLCPhysicalMS = workflow.DefinitionHLC.PhysicalMS + 1
		snapshot.HLCCounter = 0
		var body db.CronDefinitionEvent
		require.NoError(t, json.Unmarshal(original.Payload, &body))
		body.DefinitionEventUID = historicalWorkflowEvent
		body.DefinitionHLC = &historicalClock
		body.Definition = []byte(`{"version":1,"steps":null}`)
		snapshot.Payload, err = json.Marshal(body)
		require.NoError(t, err)
		snapshot.ContentHash, err = db.EventContentHash(db.EventHashInput{UID: snapshot.UID, OriginInstanceUID: snapshot.OriginInstanceUID, ProjectUID: project.UID, ProjectName: snapshot.ProjectName, IssueUID: snapshot.IssueUID, RelatedIssueUID: snapshot.RelatedIssueUID, Type: snapshot.Type, Actor: snapshot.Actor, HLCPhysicalMS: snapshot.HLCPhysicalMS, HLCCounter: snapshot.HLCCounter, CreatedAt: snapshot.CreatedAt, Payload: snapshot.Payload})
		require.NoError(t, err)
		records = append(records, &snapshot)
		target := backend.Open(t)
		t.Cleanup(func() { require.NoError(t, target.Close()) })
		require.NoError(t, target.ImportReplay(ctx, records, db.ImportOptions{}))
		p, err := target.ProjectByUID(ctx, project.UID)
		require.NoError(t, err)
		current, err := target.CronWorkflow(ctx, p.ID, workflow.UID)
		require.NoError(t, err)
		assert.Equal(t, workflow.DefinitionEventUID, current.DefinitionEventUID, "newer supported revision remains current")
		_, _, err = target.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: "New job", Actor: "worker", Definition: job.Definition})
		require.NoError(t, err, "new jobs use the supported current revision")
		q := target.(interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		})
		for _, withJob := range []bool{false, true} {
			name := "direct workflow"
			if withJob {
				name = "job with same workflow"
			}
			t.Run(name, func(t *testing.T) {
				var before, after int
				require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE project_id=$1`, p.ID).Scan(&before))
				runUID, err := uid.New()
				require.NoError(t, err)
				run := db.ObserveCronRun{ProjectID: p.ID, UID: runUID, WorkflowUID: &workflow.UID, WorkflowDefinitionEventUID: &historicalWorkflowEvent, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}}
				if withJob {
					run.JobUID, run.DefinitionEventUID = &job.UID, &job.DefinitionEventUID
				}
				_, err = target.ObserveCronRun(ctx, run)
				assert.ErrorIs(t, err, cron.ErrInvalid, "held snapshot fences its exact original revision")
				_, err = target.CronRun(ctx, p.ID, runUID)
				assert.ErrorIs(t, err, db.ErrNotFound, "rejected observation must not persist a run")
				require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE project_id=$1`, p.ID).Scan(&after))
				assert.Equal(t, before, after, "rejected observation must not persist an event")
			})
		}
	})

	runUID, err := uid.New()
	require.NoError(t, err)
	run := db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, WorkflowUID: &workflow.UID, WorkflowDefinitionEventUID: &workflow.DefinitionEventUID, Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1}}
	observed, err := store.ObserveCronRun(ctx, run)
	require.NoError(t, err)

	events, err := store.EventsByUIDs(ctx, project.ID, []string{workflow.DefinitionEventUID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	snapshot := dbtest.PortableNativeEvent(events[0])
	var body db.CronDefinitionEvent
	require.NoError(t, json.Unmarshal(snapshot.Payload, &body))
	body.DefinitionEventUID = workflow.DefinitionEventUID
	body.DefinitionHLC = &workflow.DefinitionHLC
	body.Definition = []byte(`{"version":1,"steps":[null]}`)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	plain := `"definition_event_uid":"` + workflow.DefinitionEventUID + `"`
	escaped := fmt.Sprintf(`"definition_event_uid":"\u%04x%s"`, workflow.DefinitionEventUID[0], workflow.DefinitionEventUID[1:])
	require.Contains(t, string(raw), plain)
	snapshot.Payload = []byte(strings.Replace(string(raw), plain, escaped, 1))
	snapshot.EventUID, err = uid.New()
	require.NoError(t, err)
	snapshot.Type = "cron.workflow.snapshot"
	dbtest.ResignNativeEvent(t, &snapshot)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	_, err = q.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, snapshot.EventUID, snapshot.OriginInstanceUID, project.ID, snapshot.ProjectName, snapshot.Type, snapshot.Actor, string(snapshot.Payload), snapshot.HLCPhysicalMS, snapshot.HLCCounter, snapshot.ContentHash, snapshot.CreatedAt.UTC().Format(db.EventTimestampFormat))
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `DELETE FROM events WHERE uid=$1`, workflow.DefinitionEventUID)
	require.NoError(t, err)

	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Held workflow job", Actor: "worker", Definition: job.Definition})
	require.ErrorIs(t, err, cron.ErrInvalid, "new job must reject held snapshot")
	fresh := run
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.WorkflowUID, fresh.WorkflowDefinitionEventUID = nil, nil
	_, err = store.ObserveCronRun(ctx, fresh)
	require.ErrorIs(t, err, cron.ErrInvalid, "job-only running must reject held snapshot")
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.WorkflowUID, fresh.WorkflowDefinitionEventUID = &workflow.UID, &historicalWorkflowEvent
	_, err = store.ObserveCronRun(ctx, fresh)
	assert.NoError(t, err, "a supported historical revision of the job's workflow remains admissible")
	var eventsBefore, eventsAfter int
	require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE project_id=$1`, project.ID).Scan(&eventsBefore))
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.WorkflowUID, fresh.WorkflowDefinitionEventUID = &sibling.UID, &sibling.DefinitionEventUID
	_, err = store.ObserveCronRun(ctx, fresh)
	assert.ErrorIs(t, err, cron.ErrInvalid, "a healthy direct workflow must not bypass the job's held workflow")
	_, err = store.CronRun(ctx, project.ID, fresh.UID)
	assert.ErrorIs(t, err, db.ErrNotFound, "rejected running evidence must not persist a run")
	require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE project_id=$1`, project.ID).Scan(&eventsAfter))
	assert.Equal(t, eventsBefore, eventsAfter, "rejected running evidence must not persist an event")
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.WorkflowUID, fresh.WorkflowDefinitionEventUID = nil, nil
	fresh.Status = "succeeded"
	_, err = store.ObserveCronRun(ctx, fresh)
	assert.NoError(t, err, "terminal job-only evidence remains valid")
	fresh.UID, err = uid.New()
	require.NoError(t, err)
	fresh.WorkflowUID, fresh.WorkflowDefinitionEventUID = &workflow.UID, &workflow.DefinitionEventUID
	fresh.Status = "running"
	_, err = store.ObserveCronRun(ctx, fresh)
	require.ErrorIs(t, err, cron.ErrInvalid, "workflow-named running must reject held snapshot")
	run.Status, run.ExpectedRevision = "succeeded", observed.Run.Revision
	_, err = store.ObserveCronRun(ctx, run)
	assert.NoError(t, err, "existing run can finish")

	_, err = store.CronWorkflow(ctx, project.ID, workflow.UID)
	assert.Error(t, err, "held workflow must not be readable")
	_, err = store.CronWorkflow(ctx, project.ID, sibling.UID)
	assert.NoError(t, err, "healthy sibling remains readable")
	for _, includeDeleted := range []bool{false, true} {
		listed, listErr := store.ListCronWorkflows(ctx, db.CronList{ProjectID: project.ID, IncludeDeleted: includeDeleted})
		require.NoError(t, listErr)
		ids := make([]string, 0, len(listed))
		for _, item := range listed {
			ids = append(ids, item.UID)
		}
		assert.NotContains(t, ids, workflow.UID, "held workflow omitted, include deleted %t", includeDeleted)
		assert.Contains(t, ids, sibling.UID, "healthy sibling included, include deleted %t", includeDeleted)
		catalog, catalogErr := store.ListCronWorkflowCatalog(ctx, db.CronList{ProjectID: project.ID, IncludeDeleted: includeDeleted})
		require.NoError(t, catalogErr)
		assert.Equal(t, listed, catalog.Workflows, "catalog workflows match the ordinary list, include deleted %t", includeDeleted)
		assert.Equal(t, []string{workflow.UID}, catalog.HeldUIDs, "catalog reports the held revision, include deleted %t", includeDeleted)
	}
	siblingJob := job.Definition
	siblingJob.Action.WorkflowUID = sibling.UID
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Sibling job", Actor: "worker", Definition: siblingJob})
	assert.NoError(t, err, "healthy sibling admits jobs")

	winner, _, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, ExpectedEventUID: workflow.DefinitionEventUID, Name: "Supported winner", Actor: "worker", Definition: workflow.Definition})
	require.NoError(t, err)
	got, err := store.CronWorkflow(ctx, project.ID, workflow.UID)
	require.NoError(t, err)
	assert.Equal(t, winner.DefinitionEventUID, got.DefinitionEventUID)
	listed, err := store.ListCronWorkflows(ctx, db.CronList{ProjectID: project.ID})
	require.NoError(t, err)
	ids := make([]string, 0, len(listed))
	for _, item := range listed {
		ids = append(ids, item.UID)
	}
	assert.Contains(t, ids, workflow.UID, "newer supported winner is listed")
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Winner job", Actor: "worker", Definition: job.Definition})
	assert.NoError(t, err, "newer supported winner admits jobs")
	return nil
}
