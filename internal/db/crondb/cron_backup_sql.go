package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func cronExport[T any](ctx context.Context, query db.CronQuery, filter db.ExportFilter, table, columns string, hasDeletedAt bool, scan func(*sql.Rows) (T, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		statement := "SELECT " + columns + " FROM " + table + " WHERE 1=1"
		if !filter.IncludeDeleted {
			statement += " AND project_id IN (SELECT id FROM projects WHERE deleted_at IS NULL)"
			if hasDeletedAt {
				statement += " AND deleted_at IS NULL"
			}
		}
		var args []any
		if filter.ProjectID != nil {
			statement += " AND project_id=$1"
			args = append(args, *filter.ProjectID)
		}
		statement += " ORDER BY 1"
		rows, err := query(ctx, statement, args...)
		if err != nil {
			yield(zero, err)
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			value, err := scan(rows)
			if !yield(value, err) || err != nil {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(zero, err)
		}
	}
}

type cronOptionalTime struct{ target **time.Time }

func (s cronOptionalTime) Scan(value any) error {
	if value == nil {
		*s.target = nil
		return nil
	}
	var parsed time.Time
	if err := (db.CronTime{Target: &parsed}).Scan(value); err != nil {
		return err
	}
	*s.target = &parsed
	return nil
}

// cronTimeValue formats optional run timestamps as UTC time.RFC3339Nano.
// CronSQL.RunStats relies on this exact UTC format and the 4-digit UTC year
// enforced by ValidateCronRun when padding started_at in SQL.
func cronTimeValue(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

const cronRunColumns = `id,uid,project_id,job_uid,definition_event_uid,workflow_uid,workflow_definition_event_uid,occurrence_key,issue_uid,actor,teammate,executor_label,status,summary_json,revision,created_at,started_at,ended_at,updated_at`

// ExportCronRunsSQL streams attributed observations within the export scope.
func ExportCronRunsSQL(ctx context.Context, query db.CronQuery, filter db.ExportFilter) iter.Seq2[db.CronRunExport, error] {
	return cronExport(ctx, query, filter, "cron_runs", cronRunColumns, false, scanCronRun)
}
func scanCronRun(row *sql.Rows) (db.CronRunExport, error) { return scanCronRunRow(row) }

// scanCronRunRow reads a row selected with cronRunColumns.
func scanCronRunRow(row interface{ Scan(...any) error }) (db.CronRunExport, error) {
	var value db.CronRunExport
	return value, scanCronRunInto(row, &value)
}

// cronRunNameColumns resolve a run's job, workflow and issue names at read
// time. Definitions and issues stay readable after a soft delete, so a deleted
// referent still names its runs. A cron_runs row must be in scope.
const cronRunNameColumns = `(SELECT name FROM cron_jobs WHERE cron_jobs.uid=cron_runs.job_uid),(SELECT name FROM cron_workflows WHERE cron_workflows.uid=cron_runs.workflow_uid),(SELECT short_id FROM issues WHERE issues.uid=cron_runs.issue_uid)`

// cronRunReadColumns is the run row with its resolved names appended.
const cronRunReadColumns = cronRunColumns + "," + cronRunNameColumns

// scanCronRunNamedRow reads a row selected with cronRunReadColumns.
func scanCronRunNamedRow(row interface{ Scan(...any) error }) (db.CronRunView, error) {
	var export db.CronRunExport
	var view db.CronRunView
	err := scanCronRunInto(row, &export, &view.JobName, &view.WorkflowName, &view.IssueShortID)
	view.CronRun = db.CronRun(export)
	return view, err
}

// scanCronRunInto scans the cronRunColumns fields, then any extra columns.
func scanCronRunInto(row interface{ Scan(...any) error }, value *db.CronRunExport, extra ...any) error {
	var summary string
	dest := append([]any{&value.ID, &value.UID, &value.ProjectID, &value.JobUID, &value.DefinitionEventUID, &value.WorkflowUID, &value.WorkflowDefinitionEventUID, &value.OccurrenceKey, &value.IssueUID, &value.Actor, &value.Teammate, &value.ExecutorLabel, &value.Status, &summary, &value.Revision, db.CronTime{Target: &value.CreatedAt}, cronOptionalTime{&value.StartedAt}, cronOptionalTime{&value.EndedAt}, db.CronTime{Target: &value.UpdatedAt}}, extra...)
	if err := row.Scan(dest...); err != nil {
		return err
	}
	var err error
	value.Summary, err = cron.ParseSummary([]byte(summary))
	return err
}
func replayCronRun(ctx context.Context, tx *sql.Tx, value *db.CronRunExport, postgres bool) error {
	return insertCronRun(ctx, tx, db.CronRun(*value), postgres, true)
}
func insertCronRun(ctx context.Context, tx *sql.Tx, value db.CronRun, postgres, withID bool) error {
	summary, err := json.Marshal(value.Summary)
	if err != nil {
		return err
	}
	columns := cronRunColumns
	args := []any{value.ID, value.UID, value.ProjectID, value.JobUID, value.DefinitionEventUID, value.WorkflowUID, value.WorkflowDefinitionEventUID, value.OccurrenceKey, value.IssueUID, value.Actor, value.Teammate, value.ExecutorLabel, value.Status, string(summary), value.Revision, value.CreatedAt.UTC().Format(db.CronRunCreatedAtFormat), cronTimeValue(value.StartedAt), cronTimeValue(value.EndedAt), value.UpdatedAt.UTC().Format(time.RFC3339Nano)}
	override := ""
	if !withID {
		columns = strings.TrimPrefix(columns, "id,")
		args = args[1:]
	} else if postgres {
		override = " OVERRIDING SYSTEM VALUE"
	}
	slots := make([]string, len(args))
	for i := range slots {
		slots[i] = fmt.Sprintf("$%d", i+1)
	}
	// A concurrent writer can claim the same fresh UID in another project after
	// the caller's existence check. Report that as a conflict, not a raw
	// constraint failure. Restore inserts keep their row IDs and run alone.
	conflict := ""
	if !withID {
		conflict = " ON CONFLICT(uid) DO NOTHING"
	}
	inserted, err := tx.ExecContext(ctx, "INSERT INTO cron_runs("+columns+")"+override+" VALUES("+strings.Join(slots, ",")+")"+conflict, args...) //nolint:gosec // Only fixed schema columns, Boolean-selected tables/identity syntax and generated placeholders enter SQL; row values are bound.
	if err != nil || withID {
		return err
	}
	return requireOneCronRow(inserted)
}

// requireOneCronRow turns an insert or compare-and-swap that changed no row
// into ErrCronConflict.
func requireOneCronRow(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return db.ErrCronConflict
	}
	return nil
}

// ExportCronJobsSQL streams job documents with their winning provenance.
func ExportCronJobsSQL(ctx context.Context, query db.CronQuery, filter db.ExportFilter) iter.Seq2[db.CronJobExport, error] {
	return cronExport(ctx, query, filter, "cron_jobs", cronDefinitionColumns, true, func(rows *sql.Rows) (db.CronJobExport, error) {
		row, err := scanCron(rows)
		if err != nil {
			return db.CronJobExport{}, err
		}
		value, err := jobFromRow(row)
		return db.CronJobExport(value), err
	})
}

// ExportCronWorkflowsSQL streams workflow documents with their winning provenance.
func ExportCronWorkflowsSQL(ctx context.Context, query db.CronQuery, filter db.ExportFilter) iter.Seq2[db.CronWorkflowExport, error] {
	return cronExport(ctx, query, filter, "cron_workflows", cronDefinitionColumns, true, func(rows *sql.Rows) (db.CronWorkflowExport, error) {
		row, err := scanCron(rows)
		if err != nil {
			return db.CronWorkflowExport{}, err
		}
		definition, err := cron.DecodeHistoricalWorkflow(row.document)
		if err != nil {
			return db.CronWorkflowExport{}, err
		}
		value := db.CronWorkflowExport{CronDefinition: row.CronDefinition, Definition: definition}
		if _, err := cron.DecodeWorkflow(row.document); err != nil {
			value.RawDefinition = append([]byte(nil), row.document...)
		}
		return value, nil
	})
}

// ReplayCronRecord is called inside the backend's ordinary restore
// transaction. No execution permission is stored or restored.
func ReplayCronRecord(ctx context.Context, tx *sql.Tx, record db.ImportRecord, postgres bool) error {
	switch value := record.(type) {
	case *db.CronRunExport:
		return replayCronRun(ctx, tx, value, postgres)
	case *db.CronJobExport:
		return replayCronDefinition(ctx, tx, value.CronDefinition, value.Definition, true, postgres)
	case *db.CronWorkflowExport:
		if len(value.RawDefinition) != 0 {
			return replayCronDefinition(ctx, tx, value.CronDefinition, value.RawDefinition, false, postgres)
		}
		return replayCronDefinition(ctx, tx, value.CronDefinition, value.Definition, false, postgres)
	default:
		return fmt.Errorf("unsupported cron record %T", record)
	}
}
func replayCronDefinition(ctx context.Context, tx *sql.Tx, value db.CronDefinition, definition any, job bool, postgres bool) error {
	document, err := cronDefinitionJSON(definition)
	if err != nil {
		return err
	}
	clock, err := json.Marshal(value.DefinitionHLC)
	if err != nil {
		return err
	}
	columns := cronDefinitionColumns
	args := []any{value.ID, value.UID, value.ProjectID, value.Name, string(document), value.DefinitionEventUID, string(clock), value.Author, value.Revision, value.CreatedAt.UTC().Format(time.RFC3339Nano), value.UpdatedAt.UTC().Format(time.RFC3339Nano), cronTimeValue(value.DeletedAt)}
	slots := make([]string, len(args))
	for i := range slots {
		slots[i] = fmt.Sprintf("$%d", i+1)
	}
	override := ""
	if postgres {
		override = " OVERRIDING SYSTEM VALUE"
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO "+cronTable(job)+"("+columns+")"+override+" VALUES("+strings.Join(slots, ",")+")", args...) //nolint:gosec // Only fixed schema columns, Boolean-selected tables/identity syntax and generated placeholders enter SQL; row values are bound.
	return err
}

func cronDefinitionJSON(definition any) ([]byte, error) {
	if raw, ok := definition.(jsontext.Value); ok {
		return raw, nil
	}
	return json.Marshal(definition)
}
