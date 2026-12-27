package crondb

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
	"go.kenn.io/kata/internal/db"
)

// Run reads an independent observation through its project-scoped UID.
func (a CronSQL) Run(ctx context.Context, projectID int64, id string) (db.CronRunView, error) {
	value, err := scanCronRunNamedRow(a.Query.QueryRowContext(ctx, "SELECT "+cronRunReadColumns+" FROM cron_runs WHERE project_id=$1 AND uid=$2", projectID, strings.ToUpper(id)))
	if errors.Is(err, sql.ErrNoRows) {
		err = db.ErrNotFound
	}
	return value, err
}

// Runs reads a bounded creation-time and UID-ordered history page for one
// project or the fleet.
func (a CronSQL) Runs(ctx context.Context, in db.CronRunList) ([]db.CronRunView, error) {
	in, err := db.NormalizeCronRunList(in)
	if err != nil {
		return nil, err
	}
	args := []any{}
	bind := func(value any) string { args = append(args, value); return fmt.Sprintf("$%d", len(args)) }
	var scope string
	if in.ProjectID > 0 {
		scope = "project_id=" + bind(in.ProjectID)
	} else {
		scope = cronProjectPredicate(ctx, in.ProjectIDs, &args)
	}
	var query strings.Builder
	query.WriteString("SELECT " + cronRunReadColumns + " FROM cron_runs WHERE " + scope)
	if in.BeforeUID != "" {
		// The cursor must be in scope but need not match the filters. A
		// missing and an out-of-scope cursor fail alike on every route.
		lookup := fmt.Sprintf("SELECT "+cronRunColumns+" FROM cron_runs WHERE %s AND uid=$%d", scope, len(args)+1)
		before, err := scanCronRunRow(a.Query.QueryRowContext(ctx, lookup, append(slices.Clone(args), in.BeforeUID)...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, db.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		at, id := bind(before.CreatedAt.UTC().Format(db.CronRunCreatedAtFormat)), bind(before.UID)
		query.WriteString(" AND (created_at<" + at + " OR (created_at=" + at + " AND uid<" + id + "))")
	}
	if in.JobUID != "" {
		query.WriteString(" AND job_uid=" + bind(in.JobUID))
	}
	if in.Reason != "" {
		parameter := bind(in.Reason)
		reason := "json_extract(summary_json,'$.reason')"
		message := "json_extract(summary_json,'$.message')"
		firstLine := "substr(" + message + ",1,length(" + parameter + ")+9)"
		newline := "char(10)"
		if a.Postgres {
			reason = "summary_json::jsonb->>'reason'"
			message = "summary_json::jsonb->>'message'"
			firstLine = "left(" + message + ",length(" + parameter + ")+9)"
			newline = "chr(10)"
		}
		// The newline participates in the match, so CRLF, trailing spaces and
		// later message lines cannot become legacy reason evidence.
		query.WriteString(" AND (" + reason + "=" + parameter + " OR (" + reason + " IS NULL AND (" + message + "='reason: '||" + parameter + " OR " + firstLine + "='reason: '||" + parameter + "||" + newline + ")))")
	}
	labels := in.ExecutorLabels
	if a.Postgres {
		// PostgreSQL text cannot hold NUL, so no stored label contains one.
		labels = slices.DeleteFunc(slices.Clone(labels), func(label string) bool { return strings.ContainsRune(label, 0) })
		if len(labels) == 0 && len(in.ExecutorLabels) > 0 {
			return []db.CronRunView{}, nil
		}
	}
	for _, filter := range []struct {
		column string
		values []string
	}{{"status", in.Statuses}, {"issue_uid", in.IssueUIDs}, {"executor_label", labels}, {"teammate", in.Teammates}} {
		if len(filter.values) > 0 {
			places := make([]string, len(filter.values))
			for n, value := range filter.values {
				places[n] = bind(value)
			}
			query.WriteString(" AND " + filter.column + " IN (" + strings.Join(places, ",") + ")")
		}
	}
	if in.Since != nil {
		query.WriteString(" AND created_at>=" + bind(in.Since.Format(db.CronRunCreatedAtFormat)))
	}
	query.WriteString(" ORDER BY created_at DESC,uid DESC LIMIT " + bind(in.Limit))
	rows, err := a.Query.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []db.CronRunView{}
	for rows.Next() {
		value, err := scanCronRunNamedRow(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, rows.Err()
}

// ObserveRun commits ordinary attributed evidence with identity and revision checks.
func (a CronSQL) ObserveRun(ctx context.Context, in db.ObserveCronRun) (db.CronRunObservationResult, error) {
	in.UID = strings.ToUpper(in.UID)
	value := db.CronRun{UID: in.UID, ProjectID: in.ProjectID, JobUID: in.JobUID, DefinitionEventUID: in.DefinitionEventUID, WorkflowUID: in.WorkflowUID, WorkflowDefinitionEventUID: in.WorkflowDefinitionEventUID, OccurrenceKey: in.OccurrenceKey, IssueUID: in.IssueUID, Actor: in.Actor, Teammate: in.Teammate, ExecutorLabel: in.ExecutorLabel, Status: in.Status, Summary: in.Summary, StartedAt: in.StartedAt, EndedAt: in.EndedAt}
	if err := db.ValidateCronRun(value); err != nil {
		return db.CronRunObservationResult{}, err
	}
	if in.ExpectedRevision < 0 {
		return db.CronRunObservationResult{}, fmt.Errorf("%w: negative expected revision", cron.ErrInvalid)
	}
	var result db.CronRunObservationResult
	err := a.transactProject(ctx, in.ProjectID, func(tx *sql.Tx) error {
		var err error
		result, err = a.observeRunTx(ctx, tx, in, value)
		return err
	})
	if err != nil {
		return db.CronRunObservationResult{}, err
	}
	return result, nil
}

func (a CronSQL) observeRunTx(ctx context.Context, tx *sql.Tx, in db.ObserveCronRun, value db.CronRun) (db.CronRunObservationResult, error) {
	result := db.CronRunObservationResult{Events: []db.Event{}}
	project, err := a.openCronProject(ctx, tx, in.ProjectID)
	if err != nil {
		if in.ReplayOnly && errors.Is(err, db.ErrFederatedReadOnly) {
			return result, nil
		}
		return result, err
	}
	if err := a.checkCronGrant(ctx, tx, project.UID, in.Access, "observe"); err != nil {
		return result, err
	}
	effectiveActor, err := a.effectiveMutationActor(ctx, tx, in.ProjectID, value.Actor)
	if err != nil {
		return result, err
	}
	requestedActor := value.Actor
	value.Actor = effectiveActor
	prior, err := scanCronRunRow(tx.QueryRowContext(ctx, "SELECT "+cronRunColumns+" FROM cron_runs WHERE uid=$1", in.UID))
	fresh := errors.Is(err, sql.ErrNoRows)
	if err != nil && !fresh {
		return result, err
	}
	if in.ReplayOnly {
		if fresh {
			return result, nil
		}
		current := db.CronRun(prior)
		replayed, err := continueCronRun(&value, current, in, requestedActor, effectiveActor)
		if err != nil || !replayed {
			return result, nil
		}
		if result.Run, err = a.runView(ctx, tx, current.UID); err != nil {
			return result, err
		}
		result.Replayed = true
		return result, nil
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	value.CreatedAt, value.UpdatedAt, value.Revision = now, now, 1
	if fresh {
		if in.ExpectedRevision != 0 {
			return result, db.ErrCronConflict
		}
		if err := a.checkFreshRunReferences(ctx, tx, project, value); err != nil {
			return result, err
		}
	} else {
		current := db.CronRun(prior)
		replayed, err := continueCronRun(&value, current, in, requestedActor, effectiveActor)
		if err != nil || replayed {
			if replayed {
				if result.Run, err = a.runView(ctx, tx, current.UID); err != nil {
					return result, err
				}
			}
			result.Replayed = replayed
			return result, err
		}
	}
	if value.Summary.UsesV2() {
		if err := checkCronSummaryBinding(ctx, tx, in.ProjectID); err != nil {
			return result, err
		}
	}
	event, err := a.insertCronRunEvent(ctx, tx, project, value, effectiveActor)
	if err != nil {
		return result, err
	}
	if err := writeCronRunRow(ctx, tx, value, fresh, in.ExpectedRevision, now); err != nil {
		return result, err
	}
	if result.Run, err = a.runView(ctx, tx, in.UID); err != nil {
		return result, err
	}
	result.Events = []db.Event{event}
	return result, nil
}

// runView reads a run with its resolved names inside tx.
func (a CronSQL) runView(ctx context.Context, tx *sql.Tx, uid string) (db.CronRunView, error) {
	return scanCronRunNamedRow(tx.QueryRowContext(ctx, "SELECT "+cronRunReadColumns+" FROM cron_runs WHERE uid=$1", uid))
}

// continueCronRun prepares value as the next revision of current. It reports
// an exact replay, and refuses an identity change or a stale revision.
func continueCronRun(value *db.CronRun, current db.CronRun, in db.ObserveCronRun, requestedActor, effectiveActor string) (bool, error) {
	value.ID = current.ID
	value.CreatedAt = current.CreatedAt
	// The run keeps the actor that started it. A push spoke substitutes its
	// bound actor for every write, so the starter may continue the run under
	// either its own name or that substitution.
	if current.Actor == requestedActor || current.Actor == effectiveActor {
		value.Actor = current.Actor
	}
	if current.ProjectID != in.ProjectID || !db.SameCronRunIdentity(current, *value) {
		return false, db.ErrCronConflict
	}
	if sameCronRunEvidence(current, *value) {
		return true, nil
	}
	if db.CronRunStatusFinal(current.Status, value.Status) {
		return false, db.ErrCronConflict
	}
	if in.ExpectedRevision != current.Revision {
		return false, db.ErrCronConflict
	}
	value.Revision = current.Revision + 1
	return false, nil
}

// checkFreshRunReferences requires a new run's job, workflow and issue
// references to belong to its project.
func (a CronSQL) checkFreshRunReferences(ctx context.Context, tx *sql.Tx, project db.Project, value db.CronRun) error {
	validator := NewCronReplayValidator(tx, a.Postgres)
	refs, err := db.CronRunReferences(project.ID, value)
	if err != nil {
		return classifyCronReferenceError(err, cron.ErrInvalid)
	}
	if err := validator.prepareReferences(ctx, refs); err != nil {
		return classifyCronReferenceError(err, cron.ErrInvalid)
	}
	for _, ref := range []struct {
		kind      string
		id, event *string
	}{{"job", value.JobUID, value.DefinitionEventUID}, {"workflow", value.WorkflowUID, value.WorkflowDefinitionEventUID}} {
		if ref.id != nil {
			if err := validator.validateLocalReference(ctx, project, ref.kind, *ref.id, *ref.event); err != nil {
				return err
			}
			if ref.kind == "workflow" && value.Status == "running" {
				document, known := validator.idx.Documents[db.CronDefinitionReference{ProjectID: project.ID, Kind: ref.kind, UID: *ref.id, Event: *ref.event}]
				if !known {
					return fmt.Errorf("%w: workflow revision document is unavailable", cron.ErrInvalid)
				}
				if _, err := cron.DecodeWorkflow([]byte(document)); err != nil {
					return fmt.Errorf("%w: workflow revision is unsupported: %v", cron.ErrInvalid, err)
				}
				support, err := workflowRevisionSupport(ctx, tx, a.Postgres, project.ID, map[string]string{*ref.event: *ref.id})
				if err != nil {
					return err
				}
				if err := support[*ref.event]; err != nil {
					return err
				}
			}
		}
	}
	if value.Status == "running" && value.JobUID != nil {
		ref := db.CronDefinitionReference{ProjectID: project.ID, Kind: "job", UID: *value.JobUID, Event: *value.DefinitionEventUID}
		if document, known := validator.idx.Documents[ref]; known {
			job, err := cron.DecodeJob([]byte(document))
			if err != nil {
				return fmt.Errorf("%w: job revision is unsupported: %v", cron.ErrInvalid, err)
			}
			if job.Action.WorkflowUID != "" && (value.WorkflowUID == nil || *value.WorkflowUID != job.Action.WorkflowUID) {
				if _, err := cronDependency(ctx, tx, a.Postgres, project.ID, "cron_workflows", "workflow", job.Action.WorkflowUID); err != nil {
					return err
				}
			}
		} else {
			return fmt.Errorf("%w: job revision document is unavailable", cron.ErrInvalid)
		}
	}
	if value.IssueUID == nil {
		return nil
	}
	var owner int64
	err = tx.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE uid=$1`, *value.IssueUID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != project.ID) {
		return fmt.Errorf("%w: issue reference does not belong to project", cron.ErrInvalid)
	}
	return err
}

func (a CronSQL) insertCronRunEvent(ctx context.Context, tx *sql.Tx, project db.Project, value db.CronRun, actor string) (db.Event, error) {
	payload, err := json.Marshal(db.NewCronRunObservation(value, project.UID))
	if err != nil {
		return db.Event{}, err
	}
	if len(payload) > db.CronObservationLimit {
		return db.Event{}, fmt.Errorf("%w: observation exceeds byte limit", cron.ErrInvalid)
	}
	return a.InsertEvent(ctx, tx, db.CronEvent{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "cron.run.observed", Actor: actor, Payload: string(payload)})
}

func writeCronRunRow(ctx context.Context, tx *sql.Tx, value db.CronRun, fresh bool, expectedRevision int64, now time.Time) error {
	if fresh {
		return insertCronRun(ctx, tx, value, false, false)
	}
	summary, err := json.Marshal(value.Summary)
	if err != nil {
		return err
	}
	changed, err := tx.ExecContext(ctx, `UPDATE cron_runs SET status=$1,summary_json=$2,started_at=$3,ended_at=$4,updated_at=$5,revision=$6 WHERE uid=$7 AND project_id=$8 AND revision=$9`, value.Status, string(summary), cronTimeValue(value.StartedAt), cronTimeValue(value.EndedAt), now.Format(time.RFC3339Nano), value.Revision, value.UID, value.ProjectID, expectedRevision)
	if err != nil {
		return err
	}
	return requireOneCronRow(changed)
}

func sameCronRunEvidence(a, b db.CronRun) bool {
	return a.Status == b.Status && reflect.DeepEqual(a.Summary, b.Summary) && sameOptionalTime(a.StartedAt, b.StartedAt) && sameOptionalTime(a.EndedAt, b.EndedAt)
}
func sameOptionalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// References point to a historical definition event, not its current revision
// or enabled state. Baselines can preserve that original UID without its edit.
func (v *CronReplayValidator) validateLocalReference(ctx context.Context, project db.Project, kind, id, event string) error {
	ref := db.CronDefinitionReference{ProjectID: project.ID, Kind: kind, UID: id, Event: event}
	if err := v.load(ctx, ref); err != nil {
		return classifyCronReferenceError(err, cron.ErrInvalid)
	}
	if actual, known := v.idx.Events[event]; known && actual == ref {
		return nil
	}
	return fmt.Errorf("%w: definition event reference does not belong to project", cron.ErrInvalid)
}

// RunStats scans only statistics evidence, with one extra row to detect truncation.
func (a CronSQL) RunStats(ctx context.Context, in db.CronRunStatsQuery) ([]cron.RunStatRow, bool, error) {
	if in.JobUID != "" && in.WorkflowUID != "" {
		return nil, false, fmt.Errorf("%w: job and workflow filters are mutually exclusive", cron.ErrInvalid)
	}
	if !in.Since.Before(in.Until) {
		return nil, false, fmt.Errorf("%w: invalid window", cron.ErrInvalid)
	}
	// Normalizes UTC time.RFC3339Nano values written by cronTimeValue (with a
	// 4-digit UTC year enforced by ValidateCronRun) to CronRunCreatedAtFormat width.
	const instant = "CASE WHEN started_at IS NULL THEN created_at ELSE substr(started_at,1,19)||'.'||substr(rtrim(substr(started_at,21),'Z')||'000000000',1,9)||'Z' END"
	var query strings.Builder
	fmt.Fprintf(&query, "SELECT status,created_at,started_at,ended_at FROM cron_runs WHERE project_id=$1 AND %s >= $2 AND %s < $3", instant, instant)
	args := []any{in.ProjectID, in.Since.UTC().Format(db.CronRunCreatedAtFormat), in.Until.UTC().Format(db.CronRunCreatedAtFormat)}
	for _, filter := range []struct{ column, value string }{{"job_uid", in.JobUID}, {"workflow_uid", in.WorkflowUID}} {
		if filter.value == "" {
			continue
		}
		value := strings.ToUpper(filter.value)
		if !db.CronUID(value) {
			return nil, false, fmt.Errorf("%w: invalid %s", cron.ErrInvalid, filter.column)
		}
		args = append(args, value)
		_, _ = fmt.Fprintf(&query, " AND %s=$%d", filter.column, len(args))
	}
	_, _ = fmt.Fprintf(&query, " ORDER BY %s DESC,uid DESC LIMIT %d", instant, cron.RunStatsScanLimit+1)
	rows, err := a.Query.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	result := []cron.RunStatRow{}
	for rows.Next() {
		var row cron.RunStatRow
		if err := rows.Scan(&row.Status, db.CronTime{Target: &row.CreatedAt}, cronOptionalTime{&row.StartedAt}, cronOptionalTime{&row.EndedAt}); err != nil {
			return nil, false, err
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(result) > cron.RunStatsScanLimit {
		return result[:cron.RunStatsScanLimit], true, nil
	}
	return result, false, nil
}
