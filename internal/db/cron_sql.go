package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/uid"
)

// CronSQL shares the portable definition transaction across backends.
// Each backend supplies its own retry/isolation, authorization fence, and event
// writer. SQL uses numbered placeholders supported by SQLite and PostgreSQL.
type CronSQL struct {
	PruneGate            func(context.Context, *sql.Tx, Project) error
	ReserveResetCursor   func(context.Context, *sql.Tx) (int64, error)
	RecurringChild       func(context.Context, int64, string) (*RecurringChild, error)
	LockAccess           func(context.Context, Transaction) error
	CreateIssueTx        func(context.Context, *sql.Tx, CreateIssueParams) (Issue, Event, error)
	PatchIssueMetadataTx func(context.Context, *sql.Tx, PatchIssueMetadataIn) (PatchIssueMetadataOut, error)
	InstanceUID          string
	Postgres             bool
	Query                interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
	ReadTransact   func(context.Context, func(*sql.Tx) error) error
	Transact       func(context.Context, func(*sql.Tx) error) error
	WriteGate      func(context.Context, *sql.Tx, int64) error
	EffectiveActor func(context.Context, *sql.Tx, int64, string) (string, error)
	InsertEvent    func(context.Context, *sql.Tx, CronEvent) (Event, error)
}

func (a CronSQL) effectiveMutationActor(ctx context.Context, tx *sql.Tx, projectID int64, requested string) (string, error) {
	if a.EffectiveActor == nil {
		return requested, nil
	}
	actor, err := a.EffectiveActor(ctx, tx, projectID, requested)
	if err != nil {
		return "", err
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return "", fmt.Errorf("%w: actor required", cron.ErrInvalid)
	}
	return actor, nil
}

// CronEvent carries the attributed event returned by a definition transaction.
type CronEvent struct {
	IssueID                                       *int64
	IssueUID                                      *string
	ProjectID                                     int64
	ProjectUID, ProjectName, Type, Actor, Payload string
}

const cronDefinitionColumns = `id,uid,project_id,name,definition_json,definition_event_uid,definition_hlc_json,author,revision,created_at,updated_at,deleted_at`

type cronRow struct {
	CronDefinition
	document []byte
}

// scanCronRead adds derived attribution without changing persisted row scans.
// The winning event's actor is the last selected column, after any extra.
func scanCronRead(row interface{ Scan(...any) error }, extra ...any) (cronRow, error) {
	var actor sql.NullString
	result, err := scanCron(row, append(extra, &actor)...)
	if actor.Valid {
		result.UpdatedBy = &actor.String
	}
	return result, err
}

func scanCron(row interface{ Scan(...any) error }, extra ...any) (cronRow, error) {
	var result cronRow
	var definition, clock, created, updated string
	var deleted sql.NullString
	fields := []any{&result.ID, &result.UID, &result.ProjectID, &result.Name, &definition, &result.DefinitionEventUID, &clock, &result.Author, &result.Revision, &created, &updated, &deleted}
	fields = append(fields, extra...)
	if err := row.Scan(fields...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, ErrNotFound
		}
		return result, err
	}
	if err := json.Unmarshal([]byte(clock), &result.DefinitionHLC); err != nil {
		return result, err
	}
	var err error
	result.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return result, err
	}
	result.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return result, err
	}
	if deleted.Valid {
		value, err := time.Parse(time.RFC3339Nano, deleted.String)
		if err != nil {
			return result, err
		}
		result.DeletedAt = &value
	}
	result.document = []byte(definition)
	return result, nil
}

// cronDefinitionRead selects the winning event's actor in the same read.
// Missing history stays NULL, including after federation baseline adoption.
func cronDefinitionRead(job bool) string {
	return "SELECT d." + strings.ReplaceAll(cronDefinitionColumns, ",", ",d.") +
		",e.actor FROM " + CronTable(job) + " d LEFT JOIN events e ON e.uid=d.definition_event_uid AND e.project_id=d.project_id"
}

// CronTable names the table of jobs or of workflows.
func CronTable(job bool) string {
	if job {
		return "cron_jobs"
	}
	return "cron_workflows"
}
func jobFromRow(row cronRow) (CronJob, error) {
	result := CronJob{CronDefinition: row.CronDefinition}
	var err error
	result.Definition, err = cron.DecodeJob(row.document)
	if err != nil {
		return result, err
	}
	return result, err
}
func workflowFromRow(row cronRow) (CronWorkflow, error) {
	definition, err := cron.DecodeWorkflow(row.document)
	return CronWorkflow{CronDefinition: row.CronDefinition, Definition: definition}, err
}

// Job reads one project-scoped definition, including a retained tombstone.
func (a CronSQL) Job(ctx context.Context, project int64, id string) (CronJob, error) {
	row, err := scanCronRead(a.Query.QueryRowContext(ctx, cronDefinitionRead(true)+" WHERE d.project_id=$1 AND d.uid=$2", project, strings.ToUpper(id)))
	if err != nil {
		return CronJob{}, err
	}
	return jobFromRow(row)
}

// WorkflowMetadata reads one project-scoped workflow's provenance without
// decoding its definition document or checking historical revision support.
func (a CronSQL) WorkflowMetadata(ctx context.Context, project int64, id string) (CronDefinition, error) {
	row, err := scanCron(a.Query.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM cron_workflows WHERE project_id=$1 AND uid=$2", project, strings.ToUpper(id)))
	if err != nil {
		return CronDefinition{}, err
	}
	return row.CronDefinition, nil
}

// Workflow reads one project-scoped definition, including a retained tombstone.
func (a CronSQL) Workflow(ctx context.Context, project int64, id string) (CronWorkflow, error) {
	row, err := scanCronRead(a.Query.QueryRowContext(ctx, cronDefinitionRead(false)+" WHERE d.project_id=$1 AND d.uid=$2", project, strings.ToUpper(id)))
	if err != nil {
		return CronWorkflow{}, err
	}
	value, err := workflowFromRow(row)
	if err != nil {
		return CronWorkflow{}, err
	}
	support, err := workflowRevisionSupport(ctx, a.Query, a.Postgres, project, map[string]string{row.DefinitionEventUID: row.UID})
	if err == nil {
		err = support[row.DefinitionEventUID]
	}
	return value, err
}

func (a CronSQL) list(ctx context.Context, in CronList, job bool) ([]cronRow, error) {
	query := cronDefinitionRead(job) + " WHERE d.project_id=$1"
	if !in.IncludeDeleted {
		query += " AND d.deleted_at IS NULL"
	}
	query += " ORDER BY d.name,d.uid"
	return a.readCronRows(ctx, query, in.ProjectID)
}

func (a CronSQL) readCronRows(ctx context.Context, query string, args ...any) ([]cronRow, error) {
	rows, err := a.Query.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []cronRow{}
	for rows.Next() {
		row, err := scanCronRead(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// Jobs lists project-scoped job documents under the requested tombstone policy.
func (a CronSQL) Jobs(ctx context.Context, in CronList) ([]CronJob, error) {
	rows, err := a.list(ctx, in, true)
	if err != nil {
		return nil, err
	}
	result := []CronJob{}
	for _, row := range rows {
		value, err := jobFromRow(row)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, nil
}

// Workflows lists project-scoped workflow documents under the requested tombstone policy.
func (a CronSQL) Workflows(ctx context.Context, in CronList) ([]CronWorkflow, error) {
	catalog, err := a.WorkflowsForReplay(ctx, in, false)
	return catalog.Workflows, err
}

// WorkflowCatalog lists the same workflows as Workflows plus the UIDs of the
// rows that list omits, inside one read snapshot when ReadTransact is set. It
// also holds workflows whose winning retained revision no row can represent,
// such as an owner-restored `null` document; only this path reads those events.
func (a CronSQL) WorkflowCatalog(ctx context.Context, in CronList) (CronWorkflowCatalog, error) {
	run := func(scoped CronSQL) (CronWorkflowCatalog, error) {
		catalog, err := scoped.WorkflowsForReplay(ctx, in, false)
		if err != nil {
			return CronWorkflowCatalog{}, err
		}
		restored, err := scoped.restoredHeldWorkflows(ctx, in)
		if err != nil {
			return CronWorkflowCatalog{}, err
		}
		for _, workflowUID := range restored {
			if !slices.Contains(catalog.HeldUIDs, workflowUID) {
				catalog.HeldUIDs = append(catalog.HeldUIDs, workflowUID)
			}
		}
		slices.Sort(catalog.HeldUIDs)
		return catalog, nil
	}
	if a.ReadTransact == nil {
		return run(a)
	}
	var catalog CronWorkflowCatalog
	err := a.ReadTransact(ctx, func(tx *sql.Tx) error {
		scoped := a
		scoped.Query = tx
		var err error
		catalog, err = run(scoped)
		return err
	})
	return catalog, err
}

// restoredWorkflowEventsSQL returns only cron workflow events that could
// outrank their workflow's row, or belong to workflows without one, so
// superseded history and each live workflow's own event are never returned.
// The leading type LIKE 'cron.%' plus type IN (...) uses idx_events_cron_run_uid
// to skip cron.run.* events. A snapshot carries its definition clock in its
// payload, so snapshots are always inspected; other events' definition clock
// is their own.
func restoredWorkflowEventsSQL(postgres bool) string {
	uid, physical, counter := `json_extract(e.payload,'$.uid')`, `json_extract(w.definition_hlc_json,'$.physical_ms')`, `json_extract(w.definition_hlc_json,'$.counter')`
	if postgres {
		uid, physical, counter = `(e.payload::jsonb ->> 'uid')`, `(w.definition_hlc_json::jsonb ->> 'physical_ms')::bigint`, `(w.definition_hlc_json::jsonb ->> 'counter')::bigint`
	}
	return `SELECT e.uid,e.type,e.origin_instance_uid,e.hlc_physical_ms,e.hlc_counter,e.payload,COALESCE(w.definition_event_uid,''),COALESCE(w.definition_hlc_json,'') FROM events e LEFT JOIN cron_workflows w ON w.project_id=e.project_id AND w.uid=` + uid + ` WHERE e.project_id=$1 AND e.type LIKE 'cron.%' AND e.type IN (` + cronWorkflowEventTypesSQL() + `) AND (w.uid IS NULL OR (e.uid<>w.definition_event_uid AND (e.type='cron.workflow.snapshot' OR e.hlc_physical_ms>` + physical + ` OR (e.hlc_physical_ms=` + physical + ` AND e.hlc_counter>=` + counter + `))))`
}

// restoredHeldWorkflows names workflows whose winning retained revision is
// unsupported and that no row as new as that revision represents. Winners
// follow ReconcileOwnerCronWorkflowReplay, so superseded unsupported history
// holds nothing, and tombstoned winners follow the list's tombstone policy.
func (a CronSQL) restoredHeldWorkflows(ctx context.Context, in CronList) ([]string, error) {
	rows, err := a.Query.QueryContext(ctx, restoredWorkflowEventsSQL(a.Postgres), in.ProjectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type winner struct {
		value    CronDefinition
		document []byte
	}
	type rowState struct {
		revision string
		clock    string
	}
	winners := map[string]winner{}
	rowStates := map[string]rowState{}
	for rows.Next() {
		var e FoldEvent
		var payload, rowRevision, rowClock string
		if err := rows.Scan(&e.UID, &e.Type, &e.OriginInstanceUID, &e.HLCPhysicalMS, &e.HLCCounter, &payload, &rowRevision, &rowClock); err != nil {
			return nil, err
		}
		if !WorkflowDefinitionEvent(e.Type) {
			continue
		}
		e.Payload = []byte(payload)
		body, value, err := parseCronDefinitionEvent(e)
		if err != nil {
			continue // Restore and ingest validated it; without a clock it cannot win.
		}
		if rowRevision != "" {
			rowStates[body.UID] = rowState{revision: rowRevision, clock: rowClock}
		}
		current, exists := winners[body.UID]
		if !exists || retainedWorkflowRevisionWins(value, body.Definition, current.value, current.document) {
			winners[body.UID] = winner{value: value, document: body.Definition}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var held []string
	for workflowUID, latest := range winners {
		if !workflowDocumentHeld(string(latest.document)) || (latest.value.DeletedAt != nil && !in.IncludeDeleted) {
			continue
		}
		// A row as new as the winner is already judged by its own decoding
		// and exact revision support.
		if rs, ok := rowStates[workflowUID]; ok {
			row := CronDefinition{DefinitionEventUID: rs.revision}
			if err := json.Unmarshal([]byte(rs.clock), &row.DefinitionHLC); err != nil {
				return nil, err
			}
			if CompareClock(CronDefinitionClock(row), CronDefinitionClock(latest.value)) >= 0 {
				continue
			}
		}
		held = append(held, workflowUID)
	}
	return held, nil
}

// workflows keeps federation snapshots strict while ordinary lists omit only
// documents accepted by the historical decoder and fenced by the strict one.
// Omitted rows are reported as held UIDs.
func (a CronSQL) WorkflowsForReplay(ctx context.Context, in CronList, strict bool) (CronWorkflowCatalog, error) {
	rows, err := a.list(ctx, in, false)
	if err != nil {
		return CronWorkflowCatalog{}, err
	}
	catalog := CronWorkflowCatalog{Workflows: []CronWorkflow{}}
	revisions := map[string]string{}
	for _, row := range rows {
		value, err := workflowFromRow(row)
		if err != nil {
			if !strict {
				if _, historicalErr := cron.DecodeHistoricalWorkflow(row.document); historicalErr == nil {
					catalog.HeldUIDs = append(catalog.HeldUIDs, row.UID)
					continue
				}
			}
			return CronWorkflowCatalog{}, err
		}
		catalog.Workflows = append(catalog.Workflows, value)
		revisions[row.DefinitionEventUID] = row.UID
	}
	// CronDefinitionSnapshots has already checked retained events for strict callers.
	if strict {
		return catalog, nil
	}
	support, err := workflowRevisionSupport(ctx, a.Query, a.Postgres, in.ProjectID, revisions)
	if err != nil {
		return CronWorkflowCatalog{}, err
	}
	filtered := catalog.Workflows[:0]
	for _, value := range catalog.Workflows {
		if support[value.DefinitionEventUID] == nil {
			filtered = append(filtered, value)
		} else {
			catalog.HeldUIDs = append(catalog.HeldUIDs, value.UID)
		}
	}
	catalog.Workflows = filtered
	slices.Sort(catalog.HeldUIDs)
	return catalog, nil
}

// validateLiveDefinition applies the current rules to a definition that will
// be live after the write. A tombstone keeps whatever document it had, so an
// older row that today's rules reject can still be deleted.
func validateLiveDefinition(deleted bool, validate func() error) error {
	if deleted {
		return nil
	}
	return validate()
}

// PutJob validates and replaces a job using the expected whole-document revision.
func (a CronSQL) PutJob(ctx context.Context, in PutCronJob) (CronJob, []Event, error) {
	if err := validateLiveDefinition(in.Deleted, in.Definition.Validate); err != nil {
		return CronJob{}, nil, err
	}
	row, event, err := a.put(ctx, cronPutRequest{access: in.Access, job: true, id: in.UID, projectID: in.ProjectID, name: in.Name, expected: in.ExpectedEventUID, actor: in.Actor, deleted: in.Deleted, definition: in.Definition})
	if err != nil {
		return CronJob{}, nil, err
	}
	value, err := jobFromRow(row)
	return value, event, err
}

// PutWorkflow validates and replaces a workflow using the expected whole-document revision.
func (a CronSQL) PutWorkflow(ctx context.Context, in PutCronWorkflow) (CronWorkflow, Event, error) {
	if err := validateLiveDefinition(in.Deleted, in.Definition.Validate); err != nil {
		return CronWorkflow{}, Event{}, err
	}
	row, events, err := a.put(ctx, cronPutRequest{access: in.Access, id: in.UID, projectID: in.ProjectID, name: in.Name, expected: in.ExpectedEventUID, actor: in.Actor, deleted: in.Deleted, definition: in.Definition})
	if err != nil {
		return CronWorkflow{}, Event{}, err
	}
	value, err := workflowFromRow(row)
	if err != nil {
		return CronWorkflow{}, Event{}, err
	}
	if len(events) != 1 {
		return CronWorkflow{}, Event{}, fmt.Errorf("definition write produced %d events", len(events))
	}
	return value, events[0], nil
}

// cronPutRequest is one whole-document definition write.
type cronPutRequest struct {
	access     CronAccessCheck
	job        bool
	id         string
	projectID  int64
	name       string
	expected   string
	actor      string
	deleted    bool
	definition any
	document   []byte
}

func validCronName(name string) bool { return name != "" && len(name) <= 256 }
func checkCronUID(id string) error {
	if id != "" && !uid.Valid(id) {
		return fmt.Errorf("%w: invalid UID", cron.ErrInvalid)
	}
	return nil
}

func (a CronSQL) put(ctx context.Context, req cronPutRequest) (cronRow, []Event, error) {
	req.id = strings.ToUpper(req.id)
	req.name = strings.TrimSpace(req.name)
	req.actor = strings.TrimSpace(req.actor)
	if !validCronName(req.name) || req.actor == "" {
		return cronRow{}, nil, fmt.Errorf("%w: name and actor required", cron.ErrInvalid)
	}
	if err := checkCronUID(req.id); err != nil {
		return cronRow{}, nil, err
	}
	var err error
	if req.document, err = json.Marshal(req.definition); err != nil {
		return cronRow{}, nil, err
	}
	if req.id == "" {
		if req.id, err = uid.New(); err != nil {
			return cronRow{}, nil, err
		}
	}
	var result cronRow
	var event Event
	var extra []Event
	err = a.transactProject(ctx, req.projectID, func(tx *sql.Tx) error {
		var err error
		extra = nil
		result, event, err = a.putTx(ctx, tx, req, &extra)
		return err
	})
	if err != nil {
		return cronRow{}, nil, err
	}
	return result, append([]Event{event}, extra...), nil
}

func (a CronSQL) putTx(ctx context.Context, tx *sql.Tx, req cronPutRequest, extra *[]Event) (cronRow, Event, error) {
	project, err := a.openCronProject(ctx, tx, req.projectID)
	if err != nil {
		return cronRow{}, Event{}, err
	}
	effectiveActor, err := a.effectiveMutationActor(ctx, tx, req.projectID, req.actor)
	if err != nil {
		return cronRow{}, Event{}, err
	}
	current, readErr := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM "+CronTable(req.job)+" WHERE uid=$1", req.id))
	fresh := errors.Is(readErr, ErrNotFound)
	if readErr != nil && !fresh {
		return cronRow{}, Event{}, readErr
	}
	if err := checkCronPutState(req, current, fresh); err != nil {
		return cronRow{}, Event{}, err
	}
	if err := a.checkDefinitionGrant(ctx, tx, project.UID, req, current, fresh); err != nil {
		return cronRow{}, Event{}, err
	}
	if err := a.checkCronPutDependencies(ctx, tx, req, current); err != nil {
		return cronRow{}, Event{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	next := CronDefinition{UID: req.id, ProjectID: req.projectID, Name: req.name, Author: effectiveActor, Revision: 1, CreatedAt: now, UpdatedAt: now}
	if !fresh {
		next.CreatedAt, next.Author, next.Revision = current.CreatedAt, current.Author, current.Revision+1
	}
	if req.deleted {
		next.DeletedAt = &now
	}
	event, err := a.insertCronDefinitionEvent(ctx, tx, project, req, next, cronPutOperation(req, current, fresh), effectiveActor)
	if err != nil {
		return cronRow{}, Event{}, err
	}
	if err := writeCronDefinitionRow(ctx, tx, req, next, event, fresh); err != nil {
		return cronRow{}, Event{}, err
	}
	if req.job {
		*extra, err = a.initializeRecurringTx(ctx, tx, req, current, event)
		if err != nil {
			return cronRow{}, Event{}, err
		}
	}
	row, err := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM "+CronTable(req.job)+" WHERE uid=$1", req.id))
	row.UpdatedBy = &event.Actor
	return row, event, err
}

// openCronProject serializes cron writes for a live, writable project and
// returns its portable identity.
func (a CronSQL) openCronProject(ctx context.Context, tx *sql.Tx, projectID int64) (Project, error) {
	if err := LockCronProject(ctx, tx, projectID); err != nil {
		return Project{}, err
	}
	project, err := readCronProject(ctx, tx, projectID)
	if err != nil {
		return Project{}, err
	}
	if err := a.WriteGate(ctx, tx, projectID); err != nil {
		return Project{}, err
	}
	return project, nil
}

func readCronProject(ctx context.Context, tx *sql.Tx, projectID int64) (Project, error) {
	project := Project{ID: projectID}
	var created string
	err := tx.QueryRowContext(ctx, `SELECT uid,name,metadata,revision,created_at FROM projects WHERE id=$1 AND deleted_at IS NULL AND name<>$2`, projectID, SystemProjectName).Scan(&project.UID, &project.Name, &project.Metadata, &project.Revision, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, err
	}
	project.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return Project{}, err
	}
	return project, nil
}

// checkCronPutState enforces whole-document compare-and-swap: a create names
// no expected event, and every other write names the current winning event.
func checkCronPutState(req cronPutRequest, current cronRow, fresh bool) error {
	if fresh && (req.expected != "" || req.deleted) {
		return ErrCronConflict
	}
	if !fresh && (current.ProjectID != req.projectID || req.expected == "" || req.expected != current.DefinitionEventUID) {
		return ErrCronConflict
	}
	return nil
}

func (a CronSQL) checkCronPutDependencies(ctx context.Context, tx *sql.Tx, req cronPutRequest, current cronRow) error {
	var old cron.JobDefinition
	if req.job {
		if len(current.document) > 0 {
			var err error
			old, err = cron.DecodeJob(current.document)
			if err != nil && !req.deleted {
				return err
			}
		}
		if err := a.checkRecurringPutTx(ctx, tx, req, old); err != nil {
			return err
		}
	}
	if req.job && !req.deleted {
		return a.checkCronJobDependenciesTx(ctx, tx, req.projectID, current, old, req.definition.(cron.JobDefinition))
	}
	if !req.job && req.deleted && current.DeletedAt == nil {
		return checkWorkflowUnused(ctx, tx, a.Postgres, req.projectID, req.id)
	}
	return nil
}

// checkCronJobDependenciesTx applies the same dependency rules for writes and
// preflight validation using non-locking reads: existing native progress and
// ownership are checked before this call, pausing retains same-project
// tombstones, native enable/disable-only changes retain their gated parent,
// and all other writes require live supported dependencies.
func (a CronSQL) checkCronJobDependenciesTx(ctx context.Context, tx *sql.Tx, projectID int64, current cronRow, old, definition cron.JobDefinition) error {
	if current.DeletedAt == nil && len(current.document) > 0 {
		enabledChanged := old.Enabled != definition.Enabled
		previous := old
		previous.Enabled = definition.Enabled
		if enabledChanged && reflect.DeepEqual(previous, definition) {
			if cron.IsRecurringIssueJob(definition) {
				return nil
			}
			if !definition.Enabled {
				return checkPausedCronDependencies(ctx, tx, projectID, definition)
			}
		}
	}
	return CheckCronDependencies(ctx, tx, a.Postgres, projectID, definition)
}

func cronPutOperation(req cronPutRequest, current cronRow, fresh bool) string {
	switch {
	case fresh:
		return "created"
	case req.deleted:
		return "deleted"
	case current.DeletedAt != nil:
		return "restored"
	default:
		return "updated"
	}
}

func (a CronSQL) insertCronDefinitionEvent(ctx context.Context, tx *sql.Tx, project Project, req cronPutRequest, next CronDefinition, operation, actor string) (Event, error) {
	payload, err := json.Marshal(struct {
		UID        string     `json:"uid"`
		ProjectUID string     `json:"project_uid"`
		Name       string     `json:"name"`
		Definition any        `json:"definition"`
		Author     string     `json:"author"`
		CreatedAt  time.Time  `json:"created_at"`
		UpdatedAt  time.Time  `json:"updated_at"`
		DeletedAt  *time.Time `json:"deleted_at,omitempty"`
	}{next.UID, project.UID, next.Name, req.definition, next.Author, next.CreatedAt, next.UpdatedAt, next.DeletedAt})
	if err != nil {
		return Event{}, err
	}
	kind := "workflow"
	if req.job {
		kind = "job"
	}
	return a.InsertEvent(ctx, tx, CronEvent{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "cron." + kind + "." + operation, Actor: actor, Payload: string(payload)})
}

func writeCronDefinitionRow(ctx context.Context, tx *sql.Tx, req cronPutRequest, next CronDefinition, event Event, fresh bool) error {
	clock, err := json.Marshal(CronDefinitionHLC{Version: 1, PhysicalMS: event.HLCPhysicalMS, Counter: event.HLCCounter, OriginInstanceUID: event.OriginInstanceUID})
	if err != nil {
		return err
	}
	updatedAt := next.UpdatedAt.Format(time.RFC3339Nano)
	var deletedValue any
	if next.DeletedAt != nil {
		deletedValue = updatedAt
	}
	var written sql.Result
	if fresh {
		// A concurrent writer in another project may claim this UID after the
		// existence check; DO NOTHING turns that into a conflict.
		//nolint:gosec // Boolean selector returns one of two fixed table names; values are bound.
		written, err = tx.ExecContext(ctx, "INSERT INTO "+CronTable(req.job)+`(uid,project_id,name,definition_json,definition_event_uid,definition_hlc_json,author,revision,created_at,updated_at,deleted_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(uid) DO NOTHING`, next.UID, next.ProjectID, next.Name, string(req.document), event.UID, string(clock), next.Author, next.Revision, next.CreatedAt.Format(time.RFC3339Nano), updatedAt, deletedValue)
	} else {
		//nolint:gosec // Boolean selector returns one of two fixed tables; values are bound.
		written, err = tx.ExecContext(ctx, "UPDATE "+CronTable(req.job)+` SET name=$1,definition_json=$2,definition_event_uid=$3,definition_hlc_json=$4,revision=$5,updated_at=$6,deleted_at=$7 WHERE uid=$8 AND project_id=$9 AND definition_event_uid=$10`, next.Name, string(req.document), event.UID, string(clock), next.Revision, updatedAt, deletedValue, next.UID, next.ProjectID, req.expected)
	}
	if err != nil {
		return err
	}
	return requireOneCronRow(written)
}
