package crondb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// Validate preserves identity constraints using only this transaction's facts.
func (v *CronReplayValidator) Validate(ctx context.Context, projectID int64, event db.RemoteEvent) error {
	if event.Type != "cron.run.observed" && event.Type != "cron.run.snapshot" && !db.IsCronDefinitionEvent(event.Type) {
		_, err := v.idx.Event(projectID, db.FoldEvent{UID: event.EventUID, Type: event.Type})
		return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
	}
	e := db.FoldEvent{UID: event.EventUID, ProjectUID: event.ProjectUID, OriginInstanceUID: event.OriginInstanceUID, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, Payload: event.Payload, Type: event.Type}
	if db.IsCronDefinitionEvent(event.Type) {
		_, definition, err := db.ParseCronDefinitionEvent(e)
		if err != nil {
			return fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
		}
		kind := "workflow"
		if strings.HasPrefix(event.Type, "cron.job.") {
			kind = "job"
		}
		if err := v.load(ctx, db.CronDefinitionReference{ProjectID: projectID, Kind: kind, UID: definition.UID, Event: definition.DefinitionEventUID}); err != nil {
			return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
		}
		_, err = v.idx.Event(projectID, e)
		return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
	}
	incoming, err := db.ParseCronRunObservation(e)
	if err != nil {
		return fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
	}
	refs, err := db.CronRunReferences(projectID, incoming.CronRun)
	if err != nil {
		return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
	}
	if err := v.references(ctx, refs); err != nil {
		return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
	}
	if !v.runsLoaded[incoming.UID] {
		// Pending events may precede materialization. Load this run's history
		// before comparing identity, including observations that lost the fold.
		runJSON, err := json.Marshal([]string{incoming.UID})
		if err != nil {
			return err
		}
		//nolint:gosec // Only fixed backend SQL is concatenated; project and run UIDs are bound.
		rows, err := v.tx.QueryContext(ctx, `SELECT uid,origin_instance_uid,type,hlc_physical_ms,hlc_counter,payload FROM events WHERE project_id=$1 AND `+db.CronRunHistoryPredicateSQL(v.postgres), projectID, string(runJSON))
		if err != nil {
			return err
		}
		err = func() error {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var previous db.FoldEvent
				var payload string
				if err := rows.Scan(&previous.UID, &previous.OriginInstanceUID, &previous.Type, &previous.HLCPhysicalMS, &previous.HLCCounter, &payload); err != nil {
					return err
				}
				previous.Payload = []byte(payload)
				var body db.CronRunObservation
				if err := json.Unmarshal(previous.Payload, &body); err != nil {
					return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, err)
				}
				previous.ProjectUID = body.ProjectUID
				value, err := db.ParseCronRunObservation(previous)
				if err != nil {
					return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, err)
				}
				run := value.CronRun
				run.ProjectID = projectID
				if old, ok := v.runs[run.UID]; ok && (old.ProjectID != projectID || !db.SameCronRunIdentity(old, run)) {
					return fmt.Errorf("%w: run identity changed", db.ErrFederationIngestValidation)
				} else if ok && db.CronRunStatusFinal(old.Status, run.Status) {
					return fmt.Errorf("%w: skipped run status changed", db.ErrFederationIngestValidation)
				}
				v.runs[run.UID] = run
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
		v.runsLoaded[incoming.UID] = true
	}
	incoming.ProjectID = projectID
	previous, known := v.runs[incoming.UID]
	if !known {
		row, err := scanCronRunRow(v.tx.QueryRowContext(ctx, "SELECT "+cronRunColumns+" FROM cron_runs WHERE uid=$1", incoming.UID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			previous = db.CronRun(row)
			known = true
		}
	}
	if known && (previous.ProjectID != projectID || !db.SameCronRunIdentity(previous, incoming.CronRun)) {
		return fmt.Errorf("%w: run identity changed", db.ErrFederationIngestValidation)
	}
	if known && db.CronRunStatusFinal(previous.Status, incoming.Status) {
		return fmt.Errorf("%w: skipped run status changed", db.ErrFederationIngestValidation)
	}
	v.runs[incoming.UID] = incoming.CronRun
	// Observation envelopes themselves cannot be used as definition versions.
	if actual, known := v.idx.Events[e.UID]; known && actual.Kind != "" {
		return fmt.Errorf("%w: definition version UID names an unrelated event", db.ErrFederationIngestValidation)
	}
	v.idx.Events[e.UID] = db.CronDefinitionReference{ProjectID: projectID}
	return nil
}
func cronRunSnapshots(ctx context.Context, tx *sql.Tx, project db.Project) ([]db.CronEvent, error) {
	// A baseline must not invent newer provenance for an existing observation.
	rows, err := tx.QueryContext(ctx, `SELECT uid,origin_instance_uid,type,hlc_physical_ms,hlc_counter,payload FROM events WHERE project_id=$1 AND type IN ('cron.run.observed','cron.run.snapshot')`, project.ID)
	if err != nil {
		return nil, err
	}
	events := []db.FoldEvent{}
	for rows.Next() {
		var event db.FoldEvent
		var payload string
		event.ProjectUID = project.UID
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &event.HLCPhysicalMS, &event.HLCCounter, &payload); err != nil {
			_ = rows.Close()
			return nil, err
		}
		event.Payload = []byte(payload)
		events = append(events, event)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	folded := db.FoldEvents(events)
	var instanceUID string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&instanceUID); err != nil {
		return nil, err
	}
	result := []db.CronEvent{}
	for record, err := range ExportCronRunsSQL(ctx, tx.QueryContext, db.ExportFilter{ProjectID: &project.ID, IncludeDeleted: true}) {
		if err != nil {
			return nil, err
		}
		in := db.NewCronRunObservation(db.CronRun(record), project.UID)
		// Imported historical rows can predate observation events. Their original
		// update time/instance/UID supplies stable baseline provenance, independent
		// of the freshly generated envelope. Later observations use their original HLC.
		in.ObservationEventUID = record.UID
		clock := db.CronDefinitionHLC{Version: 1, PhysicalMS: record.UpdatedAt.UnixMilli(), OriginInstanceUID: instanceUID}
		if original, ok := folded.CronRuns[record.UID]; ok {
			in.ObservationEventUID = original.ObservationEventUID
			clock = original.ObservationHLC
		}
		in.ObservationHLC = &clock
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		result = append(result, db.CronEvent{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "cron.run.snapshot", Payload: string(raw)})
	}
	return result, nil
}

func materializeCronRuns(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, p db.FoldProjection, validator *CronReplayValidator) error {
	if len(p.CronRuns) == 0 {
		return nil
	}
	allRefs := []db.CronDefinitionReference{}
	for _, folded := range p.CronRuns {
		refs, err := db.CronRunReferences(projectID, folded.CronRun)
		if err != nil {
			return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
		}
		allRefs = append(allRefs, refs...)
	}
	if err := validator.prepareReferences(ctx, allRefs); err != nil {
		return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
	}
	for _, folded := range p.CronRuns {
		run := folded.CronRun
		run.ProjectID = projectID
		if folded.ProjectUID != projectUID {
			return fmt.Errorf("%w: run project mismatch", db.ErrFederationIngestValidation)
		}
		refs, err := db.CronRunReferences(projectID, run)
		if err != nil {
			return fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
		}
		if err := validator.references(ctx, refs); err != nil {
			return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
		}
		old, err := scanCronRunRow(tx.QueryRowContext(ctx, "SELECT "+cronRunColumns+" FROM cron_runs WHERE uid=$1", run.UID))
		if errors.Is(err, sql.ErrNoRows) {
			if err := insertCronRun(ctx, tx, run, false, false); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		existing := db.CronRun(old)
		if existing.ProjectID != projectID || !db.SameCronRunIdentity(existing, run) {
			return fmt.Errorf("%w: run identity changed", db.ErrFederationIngestValidation)
		}
		if db.CronRunStatusFinal(existing.Status, run.Status) {
			return fmt.Errorf("%w: skipped run status changed", db.ErrFederationIngestValidation)
		}
		if sameCronRunEvidence(existing, run) {
			// A replica may have advanced its local CAS revision when a winning
			// peer observation replaced different evidence at the same source
			// revision. Keep that token across idempotent materialization.
			if run.Revision < existing.Revision {
				run.Revision = existing.Revision
			}
		} else {
			// Source revisions are not globally unique: two peers can both
			// replace revision 1 with different revision-2 evidence. When the
			// later winning observation changes this row, advance the local CAS
			// token even when its source revision has not advanced.
			if existing.Revision == 1<<63-1 {
				return fmt.Errorf("run revision exhausted")
			}
			if run.Revision <= existing.Revision {
				run.Revision = existing.Revision + 1
			}
		}
		if sameCronRunEvidence(existing, run) && existing.Revision == run.Revision && existing.UpdatedAt.Equal(run.UpdatedAt) {
			continue
		}
		summary, err := json.Marshal(run.Summary)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE cron_runs SET status=$1,summary_json=$2,revision=$3,started_at=$4,ended_at=$5,updated_at=$6 WHERE uid=$7 AND project_id=$8`, run.Status, string(summary), run.Revision, cronTimeValue(run.StartedAt), cronTimeValue(run.EndedAt), run.UpdatedAt.UTC().Format(time.RFC3339Nano), run.UID, projectID)
		if err != nil {
			return err
		}
	}
	return nil
}
