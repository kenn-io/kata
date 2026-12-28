package crondb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

func classifyCronReferenceError(err, validation error) error {
	if _, ok := errors.AsType[*db.CronReferenceValidationError](err); ok {
		return fmt.Errorf("%w: %w", validation, err)
	}
	return err
}

// CronReplayValidator belongs to one write transaction. Its facts never survive
// commit/retry, and are historical identity evidence, not execution permission.
type CronReplayValidator struct {
	tx              *sql.Tx
	postgres        bool
	idx             *db.CronReferenceIndex
	loaded          map[db.CronDefinitionReference]bool
	historyPrepared map[db.CronDefinitionReference]bool
	ownersLoaded    map[db.CronDefinitionIdentity]bool
	eventsLoaded    map[string]bool
	eventsFound     map[string]bool
	runsLoaded      map[string]bool
	runs            map[string]db.CronRun
}

// NewCronReplayValidator creates ephemeral transaction/batch reference data.
// SQLite is the default; PostgreSQL callers pass true for decoded JSON predicates.
// NewCronReplayValidator validates cron replay inside one transaction.
// postgres selects PostgreSQL SQL for the shared history queries.
func NewCronReplayValidator(tx *sql.Tx, postgres bool) *CronReplayValidator {
	return &CronReplayValidator{tx: tx, postgres: postgres, idx: db.NewCronReferenceIndex(), loaded: map[db.CronDefinitionReference]bool{}, historyPrepared: map[db.CronDefinitionReference]bool{}, ownersLoaded: map[db.CronDefinitionIdentity]bool{}, eventsLoaded: map[string]bool{}, eventsFound: map[string]bool{}, runsLoaded: map[string]bool{}, runs: map[string]db.CronRun{}}
}

func (v *CronReplayValidator) loadKnown(ctx context.Context, ref db.CronDefinitionReference) error {
	identity := db.CronDefinitionIdentity{Kind: ref.Kind, UID: ref.UID}
	if !v.ownersLoaded[identity] {
		table := "cron_jobs"
		if ref.Kind == "workflow" {
			table = "cron_workflows"
		}
		current := db.CronDefinitionReference{Kind: ref.Kind, UID: ref.UID}
		var document string
		err := v.tx.QueryRowContext(ctx, "SELECT project_id,definition_event_uid,definition_json FROM "+table+" WHERE uid=$1", ref.UID).Scan(&current.ProjectID, &current.Event, &document)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := v.idx.Add(current); err != nil {
				return err
			}
			if old, exists := v.idx.Documents[current]; !exists || (current.Kind == "workflow" && db.WorkflowDocumentHeld(document) && !db.WorkflowDocumentHeld(old)) {
				v.idx.Documents[current] = document
			}
		}
		v.ownersLoaded[identity] = true
	}
	if !v.eventsLoaded[ref.Event] {
		var e db.FoldEvent
		var projectID int64
		var payload string
		err := v.tx.QueryRowContext(ctx, `SELECT project_id,uid,type,origin_instance_uid,hlc_physical_ms,hlc_counter,payload FROM events WHERE uid=$1`, ref.Event).Scan(&projectID, &e.UID, &e.Type, &e.OriginInstanceUID, &e.HLCPhysicalMS, &e.HLCCounter, &payload)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			v.eventsFound[ref.Event] = true
			e.Payload = []byte(payload)
			refs, err := v.idx.Event(projectID, e)
			if err != nil {
				return err
			}
			for _, r := range refs {
				if err := v.idx.Add(r); err != nil {
					return err
				}
			}
		}
		v.eventsLoaded[ref.Event] = true
	}
	if err := v.idx.Check(ref); err != nil {
		return err
	}
	return nil
}
func (v *CronReplayValidator) load(ctx context.Context, ref db.CronDefinitionReference) error {
	if !v.loaded[ref] {
		if err := v.prepareReferences(ctx, []db.CronDefinitionReference{ref}); err != nil {
			return err
		}
		v.loaded[ref] = true
	}
	return v.idx.Check(ref)
}

// PrepareEvents batches historical probes for incoming targets before insertion.
// Validation still runs for every event; prepared facts grant no admission.
func (v *CronReplayValidator) PrepareEvents(ctx context.Context, projectID int64, events []db.RemoteEvent) error {
	refs := []db.CronDefinitionReference{}
	for _, event := range events {
		e := db.FoldEvent{UID: event.EventUID, ProjectUID: event.ProjectUID, OriginInstanceUID: event.OriginInstanceUID, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, Payload: event.Payload, Type: event.Type}
		if db.IsCronDefinitionEvent(event.Type) {
			_, value, err := db.ParseCronDefinitionEvent(e)
			if err != nil {
				return fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
			}
			kind := "workflow"
			if strings.HasPrefix(event.Type, "cron.job.") {
				kind = "job"
			}
			refs = append(refs, db.CronDefinitionReference{ProjectID: projectID, Kind: kind, UID: value.UID, Event: value.DefinitionEventUID})
		} else if event.Type == "cron.run.observed" || event.Type == "cron.run.snapshot" {
			value, err := db.ParseCronRunObservation(e)
			if err != nil {
				return fmt.Errorf("%w: %v", db.ErrFederationIngestValidation, err)
			}
			incoming, err := db.CronRunReferences(projectID, value.CronRun)
			if err != nil {
				return classifyCronReferenceError(err, db.ErrFederationIngestValidation)
			}
			refs = append(refs, incoming...)
		}
	}
	return classifyCronReferenceError(v.prepareReferences(ctx, refs), db.ErrFederationIngestValidation)
}

func (v *CronReplayValidator) prepareReferences(ctx context.Context, refs []db.CronDefinitionReference) error {
	needed := map[db.CronDefinitionReference]bool{}
	uids, events := map[string]bool{}, map[string]bool{}
	uidList, eventList := []string{}, []string{}
	for _, ref := range refs {
		if v.historyPrepared[ref] {
			if err := v.idx.Check(ref); err != nil {
				return err
			}
			continue
		}
		if err := v.loadKnown(ctx, ref); err != nil {
			return err
		}
		if actual, known := v.idx.Events[ref.Event]; known && actual == ref && (ref.Kind != "workflow" || v.eventsFound[ref.Event]) {
			v.historyPrepared[ref] = true
			continue
		}
		needed[ref] = true
		if !uids[ref.UID] {
			uids[ref.UID] = true
			uidList = append(uidList, ref.UID)
		}
		if !events[ref.Event] {
			events[ref.Event] = true
			eventList = append(eventList, ref.Event)
		}
	}
	if len(needed) == 0 {
		return nil
	}
	uidJSON, err := json.Marshal(uidList)
	if err != nil {
		return err
	}
	eventJSON, err := json.Marshal(eventList)
	if err != nil {
		return err
	}
	for stage, query := range cronHistoricalReferenceQueries(v.postgres) {
		args := []any{string(uidJSON), string(eventJSON)}
		if stage == 0 {
			args = []any{string(eventJSON)}
		}
		rows, err := v.tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		err = func() error {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				if stage < 2 {
					var ref db.CronDefinitionReference
					if err := rows.Scan(&ref.ProjectID, &ref.Kind, &ref.UID, &ref.Event); err != nil {
						return err
					}
					if err := v.idx.Add(ref); err != nil {
						return err
					}
					continue
				}
				var e db.FoldEvent
				var projectID int64
				var payload string
				if err := rows.Scan(&projectID, &e.UID, &e.Type, &e.OriginInstanceUID, &e.HLCPhysicalMS, &e.HLCCounter, &payload); err != nil {
					return err
				}
				e.Payload = []byte(payload)
				incoming, err := v.idx.Event(projectID, e)
				if err != nil {
					return err
				}
				for _, ref := range incoming {
					if uids[ref.UID] || events[ref.Event] {
						if err := v.idx.Add(ref); err != nil {
							return err
						}
					}
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return err
		}
	}
	for ref := range needed {
		if err := v.idx.Check(ref); err != nil {
			return err
		}
		v.historyPrepared[ref] = true
	}
	return nil
}
func (v *CronReplayValidator) references(ctx context.Context, refs []db.CronDefinitionReference) error {
	if err := v.prepareReferences(ctx, refs); err != nil {
		return err
	}
	for _, ref := range refs {
		if err := v.load(ctx, ref); err != nil {
			return err
		}
		if err := v.idx.Add(ref); err != nil {
			return err
		}
	}
	return nil
}

// Fixed JSON-set queries read each historical source once per requested batch.
// The leading type LIKE 'cron.%' term matches the partial idx_events_project_cron
// index, so the event search reads only cron events, not the whole event log.
func cronHistoricalReferenceQueries(postgres bool) []string {
	if postgres {
		return []string{
			`WITH requested_versions AS (SELECT jsonb_array_elements_text($1::jsonb) AS value)
SELECT project_id,'job',uid,definition_event_uid FROM cron_jobs WHERE definition_event_uid IN (SELECT value FROM requested_versions)
UNION ALL SELECT project_id,'workflow',uid,definition_event_uid FROM cron_workflows WHERE definition_event_uid IN (SELECT value FROM requested_versions)`,
			`WITH requested_uids AS (SELECT jsonb_array_elements_text($1::jsonb) AS value), requested_versions AS (SELECT jsonb_array_elements_text($2::jsonb) AS value)
SELECT DISTINCT project_id,'job',job_uid,definition_event_uid FROM cron_runs WHERE job_uid IN (SELECT value FROM requested_uids) OR definition_event_uid IN (SELECT value FROM requested_versions)
UNION SELECT DISTINCT project_id,'workflow',workflow_uid,workflow_definition_event_uid FROM cron_runs WHERE workflow_uid IN (SELECT value FROM requested_uids) OR workflow_definition_event_uid IN (SELECT value FROM requested_versions)`,
			`WITH requested_uids AS (SELECT jsonb_array_elements_text($1::jsonb) AS value), requested_versions AS (SELECT jsonb_array_elements_text($2::jsonb) AS value)
SELECT project_id,uid,type,origin_instance_uid,hlc_physical_ms,hlc_counter,payload FROM events
WHERE type LIKE 'cron.%' AND (((type LIKE 'cron.job.%' OR type LIKE 'cron.workflow.%') AND ((payload::jsonb ->> 'uid') IN (SELECT value FROM requested_uids) OR (payload::jsonb ->> 'definition_event_uid') IN (SELECT value FROM requested_versions))) OR (type IN ('cron.run.observed','cron.run.snapshot') AND ((payload::jsonb ->> 'job_uid') IN (SELECT value FROM requested_uids) OR (payload::jsonb ->> 'workflow_uid') IN (SELECT value FROM requested_uids) OR (payload::jsonb ->> 'definition_event_uid') IN (SELECT value FROM requested_versions) OR (payload::jsonb ->> 'workflow_definition_event_uid') IN (SELECT value FROM requested_versions))))`,
		}
	}
	return []string{
		`WITH requested_versions AS (SELECT value FROM json_each($1))
SELECT project_id,'job',uid,definition_event_uid FROM cron_jobs WHERE definition_event_uid IN (SELECT value FROM requested_versions)
UNION ALL SELECT project_id,'workflow',uid,definition_event_uid FROM cron_workflows WHERE definition_event_uid IN (SELECT value FROM requested_versions)`,
		`WITH requested_uids AS (SELECT value FROM json_each($1)), requested_versions AS (SELECT value FROM json_each($2))
SELECT DISTINCT project_id,'job',job_uid,definition_event_uid FROM cron_runs WHERE job_uid IN (SELECT value FROM requested_uids) OR definition_event_uid IN (SELECT value FROM requested_versions)
UNION SELECT DISTINCT project_id,'workflow',workflow_uid,workflow_definition_event_uid FROM cron_runs WHERE workflow_uid IN (SELECT value FROM requested_uids) OR workflow_definition_event_uid IN (SELECT value FROM requested_versions)`,
		`WITH requested_uids AS (SELECT value FROM json_each($1)), requested_versions AS (SELECT value FROM json_each($2))
SELECT project_id,uid,type,origin_instance_uid,hlc_physical_ms,hlc_counter,payload FROM events
WHERE type LIKE 'cron.%' AND (((type LIKE 'cron.job.%' OR type LIKE 'cron.workflow.%') AND (json_extract(payload,'$.uid') IN (SELECT value FROM requested_uids) OR json_extract(payload,'$.definition_event_uid') IN (SELECT value FROM requested_versions))) OR (type IN ('cron.run.observed','cron.run.snapshot') AND (json_extract(payload,'$.job_uid') IN (SELECT value FROM requested_uids) OR json_extract(payload,'$.workflow_uid') IN (SELECT value FROM requested_uids) OR json_extract(payload,'$.definition_event_uid') IN (SELECT value FROM requested_versions) OR json_extract(payload,'$.workflow_definition_event_uid') IN (SELECT value FROM requested_versions))))`,
	}
}

// cronRetainedWorkflowRevisionQuery finds only project-scoped definition
// evidence: the revision's own event by UID, and later events for the same
// workflow (such as snapshots) through the cron UID index. Run observations
// never need to be read. $2 holds revisions and $3 their workflow UIDs. The
// unary plus keeps the project filter from steering SQLite off the UID index.
func cronRetainedWorkflowRevisionQuery(postgres bool) string {
	versions, uids := "SELECT value FROM json_each($2)", "SELECT value FROM json_each($3)"
	reference, workflow := "json_extract(payload,'$.definition_event_uid')", "json_extract(payload,'$.uid')"
	if postgres {
		versions, uids = "SELECT jsonb_array_elements_text($2::jsonb) AS value", "SELECT jsonb_array_elements_text($3::jsonb) AS value"
		reference, workflow = "(payload::jsonb ->> 'definition_event_uid')", "(payload::jsonb ->> 'uid')"
	}
	columns := `SELECT uid,type,origin_instance_uid,hlc_physical_ms,hlc_counter,` + reference + `,payload FROM events`
	return `WITH requested_versions AS (` + versions + `), requested_uids AS (` + uids + `)
` + columns + ` WHERE uid IN (SELECT value FROM requested_versions) AND +project_id=$1 AND type LIKE 'cron.workflow.%'
UNION ALL ` + columns + ` WHERE project_id=$1 AND type LIKE 'cron.%' AND type IN (` + cronWorkflowEventTypesSQL() + `) AND ` + workflow + ` IN (SELECT value FROM requested_uids) AND ` + reference + ` IN (SELECT value FROM requested_versions)`
}

func cronWorkflowEventTypesSQL() string {
	var names []string
	for _, declared := range db.FederationEventTypes {
		if db.WorkflowDefinitionEvent(declared.Name) {
			names = append(names, declared.Name)
		}
	}
	return db.SQLStringList(names)
}
