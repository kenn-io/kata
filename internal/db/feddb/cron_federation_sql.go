package feddb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// CronDefinitionSnapshots captures portable definitions and run history
// in the federation boundary transaction without execution coordination.
func CronDefinitionSnapshots(ctx context.Context, tx *sql.Tx, project db.Project) ([]db.CronEvent, error) {
	if err := checkRetainedWorkflowSnapshots(ctx, tx, project); err != nil {
		return nil, err
	}
	result := []db.CronEvent{}
	query := db.CronSQL{Query: tx}
	jobs, err := query.Jobs(ctx, db.CronList{ProjectID: project.ID, IncludeDeleted: true})
	if err != nil {
		return nil, err
	}
	catalog, err := query.WorkflowsForReplay(ctx, db.CronList{ProjectID: project.ID, IncludeDeleted: true}, true)
	if err != nil {
		return nil, err
	}
	workflows := catalog.Workflows
	add := func(kind string, value db.CronDefinition, definition any) error {
		raw, err := json.Marshal(definition)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(db.CronDefinitionEvent{UID: value.UID, ProjectUID: project.UID, Name: value.Name, Definition: raw, Author: value.Author, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt, DeletedAt: value.DeletedAt, DefinitionEventUID: value.DefinitionEventUID, DefinitionHLC: &value.DefinitionHLC})
		if err != nil {
			return err
		}
		result = append(result, db.CronEvent{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "cron." + kind + ".snapshot", Payload: string(payload)})
		return nil
	}
	for _, job := range jobs {
		if err := add("job", job.CronDefinition, job.Definition); err != nil {
			return nil, err
		}
	}
	for _, workflow := range workflows {
		if err := add("workflow", workflow.CronDefinition, workflow.Definition); err != nil {
			return nil, err
		}
	}
	runs, err := db.CronRunSnapshots(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	return append(result, runs...), nil
}

const retainedWorkflowSnapshotSQL = `SELECT uid,type,payload FROM events WHERE project_id=$1 AND type LIKE 'cron.%' AND type LIKE 'cron.workflow.%'`

// A restored event may have no representable projection row. Inspect retained
// definitions before replacing history with snapshots, including tombstones.
func checkRetainedWorkflowSnapshots(ctx context.Context, tx *sql.Tx, project db.Project) error {
	rows, err := tx.QueryContext(ctx, retainedWorkflowSnapshotSQL, project.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid, kind, payload string
		if err := rows.Scan(&uid, &kind, &payload); err != nil {
			return err
		}
		if err := representableWorkflowEvent(uid, kind, payload); err != nil {
			return err
		}
	}
	return rows.Err()
}

// representableWorkflowEvent refuses a retained workflow definition event
// this version cannot decode.
func representableWorkflowEvent(uid, kind, payload string) error {
	if !db.WorkflowDefinitionEvent(kind) {
		return nil
	}
	var body db.CronDefinitionEvent
	if err := json.Unmarshal([]byte(payload), &body, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: retained workflow event %s: %v", db.ErrFederationIngestValidation, uid, err)
	}
	if _, err := cron.DecodeWorkflow(body.Definition); err != nil {
		return fmt.Errorf("%w: retained workflow event %s: %v", db.ErrFederationIngestValidation, uid, err)
	}
	return nil
}

// RequireRepresentableWorkflows refuses to replace a project's history while
// it retains a workflow document this version cannot decode, whether in an
// event, a tombstone, or a restored row. Resets would otherwise discard
// evidence a compatible version needs for recovery.
func RequireRepresentableWorkflows(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if err := checkRetainedWorkflowSnapshots(ctx, tx, db.Project{ID: projectID}); err != nil {
		return err
	}
	_, err := db.CronSQL{Query: tx}.WorkflowsForReplay(ctx, db.CronList{ProjectID: projectID, IncludeDeleted: true}, true)
	if errors.Is(err, cron.ErrInvalid) {
		return fmt.Errorf("%w: retained workflow row: %w", db.ErrFederationIngestValidation, err)
	}
	return err
}

// RequireRepresentableCheckpoint refuses to overwrite an installed reset
// checkpoint whose snapshot retains an undecodable workflow document.
func RequireRepresentableCheckpoint(snapshot db.RootResetSnapshot) error {
	return eachResetSourceEvent(snapshot, func(event db.RemoteEvent) error {
		return representableWorkflowEvent(event.EventUID, event.Type, string(event.Payload))
	})
}

// CronMaterializationNeeded reports whether a federated rebuild must rewrite
// cron rows. Those rows derive only from cron events, so an ingest batch that
// accepted none leaves them unchanged; nil accepted UIDs mean a full rebuild.
func CronMaterializationNeeded(events []db.FoldEvent, acceptedEventUIDs []string) bool {
	if acceptedEventUIDs == nil {
		return true
	}
	accepted := make(map[string]bool, len(acceptedEventUIDs))
	for _, uid := range acceptedEventUIDs {
		accepted[uid] = true
	}
	for _, event := range events {
		if accepted[event.UID] && EventRequiredFeatures(event.Type) == db.CronEventFeature {
			return true
		}
	}
	return false
}

// MaterializeCronDefinitions writes the winning shared definitions and
// independent observations. Reordered references do not start execution.
func MaterializeCronDefinitions(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, p db.FoldProjection, validator *db.CronReplayValidator) error {
	if err := p.CronBlockedProjects[projectUID]; err != nil {
		return fmt.Errorf("%w: unsupported retained workflow: %v", db.ErrFederationIngestValidation, err)
	}
	put := func(job bool, value db.CronDefinition, definition any, owner string) error {
		if owner != projectUID {
			return fmt.Errorf("%w: cron project identity mismatch", db.ErrFederationIngestValidation)
		}
		table := db.CronTable(job)
		var existingProject int64
		err := tx.QueryRowContext(ctx, "SELECT project_id FROM "+table+" WHERE uid=$1", value.UID).Scan(&existingProject)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && existingProject != projectID {
			return fmt.Errorf("%w: cron UID belongs to another project", db.ErrFederationIngestValidation)
		}
		repair := false
		if err == nil && !job {
			var raw, clockJSON, eventUID, author string
			if err := tx.QueryRowContext(ctx, `SELECT definition_json,definition_hlc_json,definition_event_uid,author FROM cron_workflows WHERE uid=$1`, value.UID).Scan(&raw, &clockJSON, &eventUID, &author); err != nil {
				return err
			}
			var clock db.CronDefinitionHLC
			if err := json.Unmarshal([]byte(clockJSON), &clock); err != nil {
				return err
			}
			current := db.CronDefinition{DefinitionHLC: clock, DefinitionEventUID: eventUID}
			order := db.CompareClock(db.CronDefinitionClock(value), db.CronDefinitionClock(current))
			_, currentErr := cron.DecodeWorkflow([]byte(raw))
			incomingRaw, held := definition.(jsontext.Value)
			if currentErr != nil && order <= 0 {
				return nil
			}
			if held {
				if order < 0 {
					return nil
				}
				// Equal clocks alone do not prove that two versions are the same.
				if order == 0 && eventUID == value.DefinitionEventUID && author == value.Author && currentErr == nil {
					_, incomingErr := cron.DecodeWorkflow(incomingRaw)
					repair = incomingErr != nil
				}
			}
		}
		document, err := db.CronDefinitionJSON(definition)
		if err != nil {
			return err
		}
		clock, err := json.Marshal(value.DefinitionHLC)
		if err != nil {
			return err
		}
		//nolint:gosec // Table identifier is selected from the two fixed definition tables; values are bound.
		_, err = tx.ExecContext(ctx, "INSERT INTO "+table+`(uid,project_id,name,definition_json,definition_event_uid,definition_hlc_json,author,revision,created_at,updated_at,deleted_at)
 VALUES($1,$2,$3,$4,$5,$6,$7,1,$8,$9,$10)
 ON CONFLICT(uid) DO UPDATE SET name=excluded.name,definition_json=excluded.definition_json,definition_event_uid=excluded.definition_event_uid,definition_hlc_json=excluded.definition_hlc_json,author=excluded.author,revision=`+table+`.revision+1,created_at=excluded.created_at,updated_at=excluded.updated_at,deleted_at=excluded.deleted_at WHERE `+table+`.definition_event_uid<>excluded.definition_event_uid OR `+table+`.author<>excluded.author OR $11`, value.UID, projectID, value.Name, string(document), value.DefinitionEventUID, string(clock), value.Author, value.CreatedAt.UTC().Format(db.EventTimestampFormat), value.UpdatedAt.UTC().Format(db.EventTimestampFormat), db.CronTimeValue(value.DeletedAt), repair)
		return err
	}
	for _, job := range p.CronJobs {
		if err := put(true, job.CronDefinition, job.Definition, job.ProjectUID); err != nil {
			return err
		}
	}
	for _, workflow := range p.CronWorkflows {
		var definition any = workflow.Definition
		if len(workflow.RawDefinition) != 0 {
			definition = workflow.RawDefinition
		}
		if err := put(false, workflow.CronDefinition, definition, workflow.ProjectUID); err != nil {
			return err
		}
	}
	if err := db.MaterializeCronRuns(ctx, tx, projectID, projectUID, p, validator); err != nil {
		return err
	}
	return nil
}

// PrepareCronAdoption captures portable history before rebinding its
// project envelope; ordinary federation guards remain with the caller.
func PrepareCronAdoption(ctx context.Context, tx *sql.Tx, project db.Project, targetUID string, emptyOnly bool) ([]db.CronEvent, error) {
	// Adoption replaces history with new spoke-originated snapshots. Native
	// delivery state cannot enter through that path; refuse before rebinding or
	// deleting local history so the current authority can keep delivering.
	native, err := projectHasNativeStateForAdoption(ctx, tx, project.UID)
	if err != nil {
		return nil, err
	}
	if native {
		return nil, fmt.Errorf("%w: native recurring delivery history must remain on its owning hub", db.ErrFederatedSpokeUnsupported)
	}
	events, err := CronDefinitionSnapshots(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	if emptyOnly && len(events) > 0 {
		return nil, db.ErrFederationProjectNotEmpty
	}
	projectUID, err := json.Marshal(targetUID)
	if err != nil {
		return nil, err
	}
	for i := range events {
		payload := map[string]jsontext.Value{}
		if err := json.Unmarshal([]byte(events[i].Payload), &payload); err != nil {
			return nil, err
		}
		if payload == nil {
			return nil, fmt.Errorf("%w: adoption payload must be an object", db.ErrFederationIngestValidation)
		}
		payload["project_uid"] = projectUID
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		events[i].Payload = string(raw)
		events[i].ProjectUID = targetUID
	}
	return events, nil
}

// RequireAdoptionEventFeatures checks the emitted baseline when it contains
// session or literal argv workflow evidence. Baselines without those gated
// features retain existing adoption compatibility.
func RequireAdoptionEventFeatures(advertised string, events []db.CronEvent) error {
	required := ""
	for _, event := range events {
		features, err := PayloadRequiredFeatures(event.Type, event.Payload)
		if err != nil {
			return err
		}
		required = MergeEventFeatures(required, features)
	}
	needsSessions := RequireEventFeatures(required, CronRunSessionsEventFeature) == nil
	needsArgv := RequireEventFeatures(required, CronWorkflowArgvEventFeature) == nil
	if !needsSessions && !needsArgv {
		return nil
	}
	return RequireEventFeatures(advertised, required)
}

// ProjectPendingCronEventFeatures returns gated cron event features (sessions
// or literal argv workflows) required by local-origin unresolved cron events
// that a direct push-enabled rejoin will re-offer from cursor zero.
func ProjectPendingCronEventFeatures(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string) (string, error) {
	//nolint:gosec // Only fixed federation SQL is concatenated; project and origin UID are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.type, e.payload FROM events e
WHERE e.project_id=$1
  AND e.origin_instance_uid=$2
  AND e.type LIKE 'cron.%'
  AND (e.type IN ('cron.run.observed','cron.run.snapshot') OR e.type LIKE 'cron.workflow.%')
  AND `+FederationUnresolvedEventSQL("e"), projectID, originInstanceUID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	required := ""
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return "", err
		}
		if db.WorkflowDefinitionEvent(kind) {
			argv, err := payloadHasArgvWorkflow(kind, payload)
			if err != nil {
				return "", err
			}
			if argv {
				required = MergeEventFeatures(required, CronWorkflowArgvEventFeature)
			}
			continue
		}
		feature, err := runSessionFeature(kind, payload)
		if err != nil {
			return "", err
		}
		if feature != "" {
			required = MergeEventFeatures(required, feature)
		}
	}
	return required, rows.Err()
}
