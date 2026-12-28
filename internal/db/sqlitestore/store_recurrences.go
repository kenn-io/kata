package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/recurrence"
	"go.kenn.io/kata/internal/shortid"
	katauid "go.kenn.io/kata/internal/uid"
	sqlite3 "modernc.org/sqlite/lib"
)

// CreateRecurrence inserts a new recurrence row and returns it with the
// recurrence.created event committed by the same transaction.
func (d *Store) CreateRecurrence(ctx context.Context, in db.CreateRecurrenceIn) (db.Recurrence, db.Event, error) {
	return retryWrite2(ctx, d, func() (db.Recurrence, db.Event, error) {
		return d.createRecurrence(ctx, in)
	})
}

func (d *Store) createRecurrence(ctx context.Context, in db.CreateRecurrenceIn) (db.Recurrence, db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Recurrence{}, db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()
	rec, event, err := d.createRecurrenceTx(ctx, tx, in)
	if err != nil {
		return db.Recurrence{}, db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.Recurrence{}, db.Event{}, err
	}
	return rec, event, nil
}

func (d *Store) createRecurrenceTx(
	ctx context.Context, tx *sql.Tx, in db.CreateRecurrenceIn,
) (db.Recurrence, db.Event, error) {
	var rec db.Recurrence
	var event db.Event

	// events.project_name is NOT NULL — load it before inserting the event.
	var projectName string
	if err := tx.QueryRowContext(ctx,
		`SELECT name FROM projects WHERE id = ? AND deleted_at IS NULL`,
		in.ProjectID,
	).Scan(&projectName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return rec, event, fmt.Errorf("project %d not found", in.ProjectID)
		}
		return rec, event, err
	}
	if err := ensureProjectWritableTx(ctx, tx, in.ProjectID); err != nil {
		return rec, event, err
	}
	if err := ensureFederatedSpokeUnsupportedTx(ctx, tx, in.ProjectID); err != nil {
		return rec, event, err
	}

	recUID, err := katauid.New()
	if err != nil {
		return rec, event, fmt.Errorf("generate recurrence uid: %w", err)
	}

	normalizedLabels, err := crondb.NormalizeRecurrenceLabels(in.Template.Labels)
	if err != nil {
		return rec, event, fmt.Errorf("validate template_labels: %w", err)
	}
	labelsJSON := "[]"
	if len(normalizedLabels) > 0 {
		b, merr := json.Marshal(normalizedLabels)
		if merr != nil {
			return rec, event, fmt.Errorf("marshal labels: %w", merr)
		}
		labelsJSON = string(b)
	}
	metaJSON := "{}"
	if len(in.Template.Metadata) > 0 {
		metaJSON = string(in.Template.Metadata)
	}

	if err := crondb.ValidateRecurrenceTemplate(in.Template.Title, in.Template.Metadata); err != nil {
		return rec, event, err
	}

	// Compute the first occurrence on or after dtstart. This both validates
	// the rrule/dtstart/timezone triple at create-time (a malformed input
	// can't be persisted only to fail later during materialization) and seeds
	// next_occurrence_key so a freshly-created recurrence does not read as
	// exhausted (NULL == exhausted is the cursor invariant MaterializeNext
	// relies on).
	firstNext, err := crondb.ValidateRecurrenceCore(in.Rule, in.DTStart, in.Timezone)
	if err != nil {
		return rec, event, err
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO recurrences
		  (uid, project_id, rrule, dtstart, timezone,
		   template_title, template_body, template_owner, template_priority,
		   template_labels, template_metadata, next_occurrence_key,
		   author, revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		recUID, in.ProjectID, in.Rule, in.DTStart, in.Timezone,
		in.Template.Title, in.Template.Body,
		in.Template.Owner, in.Template.Priority,
		labelsJSON, metaJSON, firstNext, in.Actor)
	if err != nil {
		return rec, event, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return rec, event, err
	}

	templateLabels := normalizedLabels
	if templateLabels == nil {
		templateLabels = []string{}
	}
	payload, err := json.Marshal(map[string]any{
		"recurrence_uid":      recUID,
		"rrule":               in.Rule,
		"dtstart":             in.DTStart,
		"timezone":            in.Timezone,
		"template_title":      in.Template.Title,
		"template_body":       in.Template.Body,
		"template_owner":      in.Template.Owner,
		"template_priority":   in.Template.Priority,
		"template_labels":     templateLabels,
		"template_metadata":   jsontext.Value(metaJSON),
		"next_occurrence_key": firstNext,
	})
	if err != nil {
		return rec, event, fmt.Errorf("marshal event payload: %w", err)
	}
	event, err = d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   in.ProjectID,
		ProjectName: projectName,
		Type:        "recurrence.created",
		Actor:       in.Actor,
		Payload:     string(payload),
	})
	if err != nil {
		return rec, event, err
	}

	rec, err = d.getRecurrenceTx(ctx, tx, id)
	if err != nil {
		return db.Recurrence{}, db.Event{}, err
	}
	return rec, event, nil
}

// CreateRecurrenceForIssue creates a recurrence and attaches the selected
// open issue as its first occurrence in one transaction.
func (d *Store) CreateRecurrenceForIssue(
	ctx context.Context, in db.CreateRecurrenceForIssueIn,
) (db.CreateRecurrenceForIssueOut, error) {
	return retryWrite1(ctx, d, func() (db.CreateRecurrenceForIssueOut, error) {
		return d.createRecurrenceForIssue(ctx, in)
	})
}

func (d *Store) createRecurrenceForIssue(
	ctx context.Context, in db.CreateRecurrenceForIssueIn,
) (db.CreateRecurrenceForIssueOut, error) {
	var out db.CreateRecurrenceForIssueOut
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := ensureFederatedSpokeUnsupportedTx(ctx, tx, in.Recurrence.ProjectID); err != nil {
		return out, err
	}
	var issueUID, status, metadataJSON, projectName string
	var recurrenceID *int64
	var revision int64
	err = tx.QueryRowContext(ctx, `
		SELECT i.uid, i.status, i.metadata, i.recurrence_id, p.name, i.revision
		  FROM issues i JOIN projects p ON p.id = i.project_id
		 WHERE i.id = ? AND i.project_id = ? AND i.deleted_at IS NULL`,
		in.IssueID, in.Recurrence.ProjectID,
	).Scan(&issueUID, &status, &metadataJSON, &recurrenceID, &projectName, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return out, db.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	if in.IfMatchRev != nil && *in.IfMatchRev != revision {
		return out, &db.RevisionConflictError{CurrentRevision: revision}
	}
	if status != "open" {
		return out, fmt.Errorf("%w: initial recurrence issue must be open", db.ErrInvalidRecurrence)
	}
	if recurrenceID != nil {
		return out, fmt.Errorf("%w: issue is already part of a recurrence", db.ErrInvalidRecurrence)
	}

	rec, created, err := d.createRecurrenceTx(ctx, tx, in.Recurrence)
	if err != nil {
		return out, err
	}
	requireFirst := rec.NextOccurrenceKey
	if requireFirst == nil {
		return out, fmt.Errorf("%w: recurrence has no first occurrence", db.ErrInvalidRecurrence)
	}
	next, err := recurrence.Walk(rec.RRule, rec.DTStart, rec.Timezone, *requireFirst)
	if err != nil {
		return out, fmt.Errorf("walk after initial occurrence: %w", err)
	}
	updatedMetadata, err := crondb.ComposeExistingRecurrenceIssueMetadata(
		jsontext.Value(metadataJSON), *requireFirst, rec.Timezone,
	)
	if err != nil {
		return out, fmt.Errorf("compose initial recurrence issue metadata: %w", err)
	}
	updatedAt := nowTimestamp()
	if _, err := tx.ExecContext(ctx, `UPDATE issues
		SET recurrence_id = ?, occurrence_key = ?, metadata = ?,
		    revision = revision + 1, updated_at = ?
		WHERE id = ?`, rec.ID, *requireFirst, string(updatedMetadata), updatedAt, in.IssueID); err != nil {
		return out, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE recurrences
		SET next_occurrence_key = ?, last_materialized_uid = ?,
		    revision = revision + 1, updated_at = ?
		WHERE id = ?`, next, issueUID, updatedAt, rec.ID); err != nil {
		return out, err
	}
	events := []db.Event{created}
	schedule, err := crondb.RecurrenceSchedulePayload(jsontext.Value(metadataJSON), updatedMetadata, revision+1, updatedAt)
	if err != nil {
		return out, err
	}
	if len(schedule) > 0 {
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: in.Recurrence.ProjectID, ProjectName: projectName,
			IssueID: &in.IssueID, IssueUID: &issueUID, Type: "issue.metadata_updated",
			Actor: in.Recurrence.Actor, Payload: string(schedule),
		})
		if err != nil {
			return out, err
		}
		events = append(events, event)
	}
	payload, err := json.Marshal(map[string]string{
		"recurrence_uid": rec.UID, "occurrence_key": *requireFirst, "issue_uid": issueUID,
	})
	if err != nil {
		return out, fmt.Errorf("marshal recurrence.materialized payload: %w", err)
	}
	materialized, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: in.Recurrence.ProjectID, ProjectName: projectName,
		IssueID: &in.IssueID, IssueUID: &issueUID, Type: "recurrence.materialized",
		Actor: in.Recurrence.Actor, Payload: string(payload),
	})
	if err != nil {
		return out, err
	}
	rec, err = d.getRecurrenceTx(ctx, tx, rec.ID)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Recurrence = rec
	out.Events = append(events, materialized)
	return out, nil
}

// PatchRecurrence runs an If-Match-guarded UPDATE comparing each supplied
// field against the current row. It builds a per-field {from, to} diff in
// JSON, emits a recurrence.updated event with that diff, and bumps revision.
// A patch where no fields change is a no-op: no event is emitted and revision
// is not bumped.
func (d *Store) PatchRecurrence(ctx context.Context, in db.PatchRecurrenceIn) (db.PatchRecurrenceOut, error) {
	return retryWrite1(ctx, d, func() (db.PatchRecurrenceOut, error) {
		return d.patchRecurrence(ctx, in)
	})
}

func (d *Store) patchRecurrence(ctx context.Context, in db.PatchRecurrenceIn) (db.PatchRecurrenceOut, error) {
	var out db.PatchRecurrenceOut
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := d.getRecurrenceTx(ctx, tx, in.RecurrenceID)
	if errors.Is(err, db.ErrNotFound) {
		return out, fmt.Errorf("recurrence %d not found", in.RecurrenceID)
	}
	if err != nil {
		return out, err
	}
	if cur.DeletedAt != nil {
		return out, fmt.Errorf("recurrence %d soft-deleted", in.RecurrenceID)
	}
	var projectName string
	if err := tx.QueryRowContext(ctx,
		`SELECT name FROM projects WHERE id = ? AND deleted_at IS NULL`, cur.ProjectID,
	).Scan(&projectName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return out, fmt.Errorf("project %d not found", cur.ProjectID)
		}
		return out, err
	}
	if err := ensureProjectWritableTx(ctx, tx, cur.ProjectID); err != nil {
		return out, err
	}
	if err := ensureFederatedSpokeUnsupportedTx(ctx, tx, cur.ProjectID); err != nil {
		return out, err
	}
	if in.IfMatchRev != cur.Revision {
		return out, &db.RevisionConflictError{CurrentRevision: cur.Revision}
	}

	// Validate any patched template fields up front. Empty titles or
	// non-object metadata would otherwise persist and break later
	// materialization.
	if in.Update.TemplateTitle != nil || in.Update.TemplateMetadata != nil {
		nextTitle := cur.TemplateTitle
		if in.Update.TemplateTitle != nil {
			nextTitle = *in.Update.TemplateTitle
		}
		if err := crondb.ValidateRecurrenceTemplatePatch(nextTitle, jsontext.Value(cur.TemplateMetadata), in.Update.TemplateMetadata); err != nil {
			return out, err
		}
	}

	// Validate the effective (rrule, dtstart, timezone) triple if any leg
	// changes. The current row was valid when written, so unchanged values
	// don't need re-checking — but the new combination might not parse
	// (e.g. dtstart format swap that the current rule can't iterate from).
	if in.Update.Rule != nil || in.Update.DTStart != nil || in.Update.Timezone != nil {
		nextRule := cur.RRule
		if in.Update.Rule != nil {
			nextRule = *in.Update.Rule
		}
		nextDTStart := cur.DTStart
		if in.Update.DTStart != nil {
			nextDTStart = *in.Update.DTStart
		}
		nextTZ := cur.Timezone
		if in.Update.Timezone != nil {
			nextTZ = *in.Update.Timezone
		}
		if _, err := crondb.ValidateRecurrenceCore(nextRule, nextDTStart, nextTZ); err != nil {
			return out, err
		}
	}

	type diffEntry struct {
		From jsontext.Value `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	diff := map[string]diffEntry{}
	var sets []string
	var args []any

	addDiff := func(field string, from, to any) {
		fromJSON, _ := json.Marshal(from)
		toJSON, _ := json.Marshal(to)
		diff[field] = diffEntry{From: fromJSON, To: toJSON}
	}

	if in.Update.Rule != nil && *in.Update.Rule != cur.RRule {
		addDiff("rrule", cur.RRule, *in.Update.Rule)
		sets = append(sets, "rrule = ?")
		args = append(args, *in.Update.Rule)
	}
	if in.Update.DTStart != nil && *in.Update.DTStart != cur.DTStart {
		addDiff("dtstart", cur.DTStart, *in.Update.DTStart)
		sets = append(sets, "dtstart = ?")
		args = append(args, *in.Update.DTStart)
	}
	if in.Update.Timezone != nil && *in.Update.Timezone != cur.Timezone {
		addDiff("timezone", cur.Timezone, *in.Update.Timezone)
		sets = append(sets, "timezone = ?")
		args = append(args, *in.Update.Timezone)
	}
	if in.Update.TemplateTitle != nil && *in.Update.TemplateTitle != cur.TemplateTitle {
		addDiff("template_title", cur.TemplateTitle, *in.Update.TemplateTitle)
		sets = append(sets, "template_title = ?")
		args = append(args, *in.Update.TemplateTitle)
	}
	if in.Update.TemplateBody != nil && *in.Update.TemplateBody != cur.TemplateBody {
		addDiff("template_body", cur.TemplateBody, *in.Update.TemplateBody)
		sets = append(sets, "template_body = ?")
		args = append(args, *in.Update.TemplateBody)
	}
	if in.Update.ClearTemplateOwner {
		if cur.TemplateOwner != nil {
			addDiff("template_owner", cur.TemplateOwner, nil)
			sets = append(sets, "template_owner = NULL")
		}
	} else if in.Update.TemplateOwner != nil {
		var curOwner string
		if cur.TemplateOwner != nil {
			curOwner = *cur.TemplateOwner
		}
		if *in.Update.TemplateOwner != curOwner {
			addDiff("template_owner", curOwner, *in.Update.TemplateOwner)
			sets = append(sets, "template_owner = ?")
			args = append(args, *in.Update.TemplateOwner)
		}
	}
	if in.Update.ClearTemplatePriority {
		if cur.TemplatePriority != nil {
			addDiff("template_priority", cur.TemplatePriority, nil)
			sets = append(sets, "template_priority = NULL")
		}
	} else if in.Update.TemplatePriority != nil {
		if cur.TemplatePriority == nil || *cur.TemplatePriority != *in.Update.TemplatePriority {
			addDiff("template_priority", cur.TemplatePriority, *in.Update.TemplatePriority)
			sets = append(sets, "template_priority = ?")
			args = append(args, *in.Update.TemplatePriority)
		}
	}
	if in.Update.TemplateLabels != nil {
		normalized, nerr := crondb.NormalizeRecurrenceLabels(*in.Update.TemplateLabels)
		if nerr != nil {
			return out, fmt.Errorf("validate template_labels: %w", nerr)
		}
		nextLabels, merr := json.Marshal(normalized)
		if merr != nil {
			return out, fmt.Errorf("marshal labels: %w", merr)
		}
		if string(nextLabels) != string(cur.TemplateLabels) {
			addDiff("template_labels",
				jsontext.Value(cur.TemplateLabels), jsontext.Value(nextLabels))
			sets = append(sets, "template_labels = ?")
			args = append(args, string(nextLabels))
		}
	}
	if in.Update.TemplateMetadata != nil {
		if string(*in.Update.TemplateMetadata) != string(cur.TemplateMetadata) {
			addDiff("template_metadata",
				jsontext.Value(cur.TemplateMetadata), *in.Update.TemplateMetadata)
			sets = append(sets, "template_metadata = ?")
			args = append(args, string(*in.Update.TemplateMetadata))
		}
	}

	_, ruleChanged := diff["rrule"]
	_, dtstartChanged := diff["dtstart"]
	_, timezoneChanged := diff["timezone"]
	if ruleChanged || dtstartChanged || timezoneChanged {
		nextRule := cur.RRule
		if in.Update.Rule != nil {
			nextRule = *in.Update.Rule
		}
		nextDTStart := cur.DTStart
		if in.Update.DTStart != nil {
			nextDTStart = *in.Update.DTStart
		}
		nextTimezone := cur.Timezone
		if in.Update.Timezone != nil {
			nextTimezone = *in.Update.Timezone
		}
		var lastOccurrenceKey *string
		if cur.LastMaterializedUID != nil {
			var key string
			if err := tx.QueryRowContext(ctx,
				`SELECT occurrence_key FROM issues WHERE uid = ? AND recurrence_id = ?`,
				*cur.LastMaterializedUID, cur.ID,
			).Scan(&key); err != nil {
				return out, fmt.Errorf("load last materialized recurrence issue: %w", err)
			}
			lastOccurrenceKey = &key
		}
		nextCursor, err := crondb.RecomputeRecurrenceCursor(
			nextRule, nextDTStart, nextTimezone, lastOccurrenceKey,
		)
		if err != nil {
			return out, err
		}
		sets = append(sets, "next_occurrence_key = ?")
		args = append(args, nextCursor)
	}

	if len(diff) == 0 {
		// No-op: no changed fields — commit (nothing to write) and return unchanged.
		if err := tx.Commit(); err != nil {
			return out, err
		}
		out.Recurrence = cur
		out.NewRevision = cur.Revision
		out.Changed = false
		return out, nil
	}

	newRev := cur.Revision + 1
	sets = append(sets, "revision = ?", "updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')")
	args = append(args, newRev, in.RecurrenceID)
	// sets only contains column-name literals chosen above; user values are
	// parameterized via args. Safe to concatenate.
	q := "UPDATE recurrences SET " + strings.Join(sets, ", ") + " WHERE id = ?" // #nosec G202
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return out, err
	}

	eventPayload, merr := json.Marshal(struct {
		RecurrenceUID string               `json:"recurrence_uid"`
		Diff          map[string]diffEntry `json:"diff"`
		RevisionNew   int64                `json:"revision_new"`
	}{cur.UID, diff, newRev})
	if merr != nil {
		return out, fmt.Errorf("marshal event payload: %w", merr)
	}

	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   cur.ProjectID,
		ProjectName: projectName,
		Type:        "recurrence.updated",
		Actor:       in.Actor,
		Payload:     string(eventPayload),
	})
	if err != nil {
		return out, err
	}

	next, err := d.getRecurrenceTx(ctx, tx, in.RecurrenceID)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Recurrence = next
	out.Event = event
	out.NewRevision = newRev
	out.Changed = true
	return out, nil
}

// SoftDeleteRecurrence sets deleted_at on the recurrence row and emits a
// recurrence.deleted event. Returns an error if the row is already deleted
// or does not exist.
func (d *Store) SoftDeleteRecurrence(ctx context.Context, in db.SoftDeleteRecurrenceIn) (db.Event, error) {
	return retryWrite1(ctx, d, func() (db.Event, error) {
		return d.softDeleteRecurrence(ctx, in)
	})
}

func (d *Store) softDeleteRecurrence(ctx context.Context, in db.SoftDeleteRecurrenceIn) (db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var pid, revision int64
	var recUID, projectName string
	if err := tx.QueryRowContext(ctx, `
		SELECT r.project_id, r.uid, p.name, r.revision
		  FROM recurrences r JOIN projects p ON p.id = r.project_id
		 WHERE r.id = ? AND r.deleted_at IS NULL AND p.deleted_at IS NULL`,
		in.RecurrenceID,
	).Scan(&pid, &recUID, &projectName, &revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.Event{}, fmt.Errorf("recurrence %d not found or already deleted", in.RecurrenceID)
		}
		return db.Event{}, err
	}
	if err := ensureProjectWritableTx(ctx, tx, pid); err != nil {
		return db.Event{}, err
	}
	if in.IfMatchRev != revision {
		return db.Event{}, &db.RevisionConflictError{CurrentRevision: revision}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE recurrences
		   SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		       revision   = revision + 1
		 WHERE id = ?`, in.RecurrenceID,
	); err != nil {
		return db.Event{}, err
	}

	payload, merr := json.Marshal(map[string]string{"recurrence_uid": recUID})
	if merr != nil {
		return db.Event{}, fmt.Errorf("marshal event payload: %w", merr)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   pid,
		ProjectName: projectName,
		Type:        "recurrence.deleted",
		Actor:       in.Actor,
		Payload:     string(payload),
	})
	if err != nil {
		return db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.Event{}, err
	}
	return event, nil
}

// recurrenceSelectFields is the canonical SELECT column list for recurrences.
const recurrenceSelectFields = `id, uid, project_id, rrule, dtstart, timezone,
    template_title, template_body, template_owner, template_priority,
    template_labels, template_metadata, next_occurrence_key,
    last_materialized_uid, author, revision, created_at, updated_at, deleted_at`

// recurrenceSelectFieldsAliased is the same list with an "r." table alias,
// used in JOIN queries where the recurrences table is aliased as "r".
const recurrenceSelectFieldsAliased = `r.id, r.uid, r.project_id, r.rrule, r.dtstart, r.timezone,
    r.template_title, r.template_body, r.template_owner, r.template_priority,
    r.template_labels, r.template_metadata, r.next_occurrence_key,
    r.last_materialized_uid, r.author, r.revision, r.created_at, r.updated_at, r.deleted_at`

// recurrenceListFields finds last_materialized_uid from the occurrence dates,
// because older releases could leave the stored one naming an earlier task.
var recurrenceListFields = strings.Replace(recurrenceSelectFieldsAliased, "r.last_materialized_uid", `COALESCE(
    (SELECT i.uid FROM issues i WHERE i.recurrence_id = r.id AND i.occurrence_key IS NOT NULL
     ORDER BY i.occurrence_key DESC LIMIT 1), r.last_materialized_uid)`, 1)

// scanner is the common interface satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

func scanRecurrence(row scanner) (db.Recurrence, error) {
	var r db.Recurrence
	err := row.Scan(
		&r.ID, &r.UID, &r.ProjectID, &r.RRule, &r.DTStart, &r.Timezone,
		&r.TemplateTitle, &r.TemplateBody, &r.TemplateOwner, &r.TemplatePriority,
		&r.TemplateLabels, &r.TemplateMetadata, &r.NextOccurrenceKey,
		&r.LastMaterializedUID, &r.Author, &r.Revision,
		&r.CreatedAt, &r.UpdatedAt, &r.DeletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Recurrence{}, db.ErrNotFound
	}
	return r, err
}

// GetRecurrenceByID returns the recurrence with the given row id.
func (d *Store) GetRecurrenceByID(ctx context.Context, id int64) (db.Recurrence, error) {
	return scanRecurrence(d.QueryRowContext(ctx,
		"SELECT "+recurrenceSelectFields+" FROM recurrences WHERE id = ?", id))
}

func (d *Store) getRecurrenceTx(ctx context.Context, tx *sql.Tx, id int64) (db.Recurrence, error) {
	return scanRecurrence(tx.QueryRowContext(ctx,
		"SELECT "+recurrenceSelectFields+" FROM recurrences WHERE id = ?", id))
}

// GetRecurrenceByUID returns the recurrence with the given UID.
func (d *Store) GetRecurrenceByUID(ctx context.Context, recUID string) (db.Recurrence, error) {
	return scanRecurrence(d.QueryRowContext(ctx,
		"SELECT "+recurrenceSelectFields+" FROM recurrences WHERE uid = ?", recUID))
}

// ListRecurrencesByProject returns all non-deleted recurrences for projectID,
// ordered by created_at DESC. Recurrences whose parent project is soft-deleted
// (archived) are excluded alongside ordinary soft-deleted recurrence rows.
func (d *Store) ListRecurrencesByProject(ctx context.Context, projectID int64) ([]db.Recurrence, error) {
	rows, err := d.QueryContext(ctx,
		"SELECT "+recurrenceListFields+
			" FROM recurrences r JOIN projects p ON p.id = r.project_id"+
			" WHERE r.project_id = ? AND r.deleted_at IS NULL AND p.deleted_at IS NULL"+
			" ORDER BY r.created_at DESC",
		projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []db.Recurrence
	for rows.Next() {
		r, err := scanRecurrence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MaterializeNext opens a transaction, materializes the recurrence's next
// instance past afterKey, and commits. CloseIssue uses the private
// materializeNextTx helper instead so the close and the materialization commit
// atomically in one transaction.
func (d *Store) MaterializeNext(
	ctx context.Context, recurrenceID int64, afterKey, actor string,
) (db.MaterializeNextOut, error) {
	return retryWrite1(ctx, d, func() (db.MaterializeNextOut, error) {
		return d.materializeNext(ctx, recurrenceID, afterKey, actor)
	})
}

func (d *Store) materializeNext(
	ctx context.Context, recurrenceID int64, afterKey, actor string,
) (db.MaterializeNextOut, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.MaterializeNextOut{}, err
	}
	defer func() { _ = tx.Rollback() }()
	out, err := d.materializeNextTx(ctx, tx, recurrenceID, afterKey, false, actor)
	if err != nil {
		return db.MaterializeNextOut{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.MaterializeNextOut{}, err
	}
	return out, nil
}

// advanceRecurrenceTx creates the occurrence after issue, which the caller just
// closed as done, and returns the events that follow afterEventID. It does
// nothing when issue has no recurrence or is not its latest occurrence.
func (d *Store) advanceRecurrenceTx(ctx context.Context, tx *sql.Tx, issue db.Issue, actor string, afterEventID int64) ([]db.Event, error) {
	if issue.RecurrenceID == nil || issue.OccurrenceKey == nil {
		return []db.Event{}, nil
	}
	if _, err := d.materializeNextTx(db.WithoutEventTeammate(ctx), tx, *issue.RecurrenceID, *issue.OccurrenceKey, true, actor); err != nil {
		return nil, fmt.Errorf("materialize next recurrence: %w", err)
	}
	generated, err := eventsAfterTx(ctx, tx, afterEventID)
	if err != nil {
		return nil, fmt.Errorf("load recurrence materialization events: %w", err)
	}
	return generated, nil
}

// materializeNextTx walks the recurrence's RRULE past afterKey, inserts the next
// issue instance in the same tx (seeded from the template), and emits
// issue.created + recurrence.materialized events. If the new issue's
// (recurrence_id, occurrence_key) collides with an existing row (race with
// another writer), it emits recurrence.materialization_skipped instead and
// advances next_occurrence_key one step past the duplicate so future
// materializations don't loop on the same key. When the rule is exhausted,
// next_occurrence_key is set to NULL — consumers derive "exhausted" state
// from that NULL rather than a dedicated event.
func (d *Store) materializeNextTx(
	ctx context.Context, tx *sql.Tx, recurrenceID int64, afterKey string, latestOnly bool, actor string,
) (db.MaterializeNextOut, error) {
	var out db.MaterializeNextOut

	var (
		r           db.Recurrence
		projectName string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT r.id, r.uid, r.project_id, p.name,
		       r.rrule, r.dtstart, r.timezone,
		       r.template_title, r.template_body, r.template_owner, r.template_priority,
		       r.template_labels, r.template_metadata, r.next_occurrence_key,
		       r.last_materialized_uid, r.author, r.revision,
		       r.created_at, r.updated_at, r.deleted_at
		  FROM recurrences r JOIN projects p ON p.id = r.project_id
		 WHERE r.id = ?`, recurrenceID,
	).Scan(&r.ID, &r.UID, &r.ProjectID, &projectName,
		&r.RRule, &r.DTStart, &r.Timezone,
		&r.TemplateTitle, &r.TemplateBody, &r.TemplateOwner, &r.TemplatePriority,
		&r.TemplateLabels, &r.TemplateMetadata, &r.NextOccurrenceKey,
		&r.LastMaterializedUID, &r.Author, &r.Revision,
		&r.CreatedAt, &r.UpdatedAt, &r.DeletedAt)
	if err != nil {
		return out, err
	}
	if r.DeletedAt != nil {
		return out, nil
	}
	// Only the latest task advances the series. last_materialized_uid can name an
	// earlier one, because older releases moved it back when that task closed again.
	if latestOnly {
		var superseded bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM issues WHERE recurrence_id = ? AND occurrence_key > ?)`,
			recurrenceID, afterKey,
		).Scan(&superseded); err != nil || superseded {
			return out, err
		}
	}
	if err := ensureProjectWritableTx(ctx, tx, r.ProjectID); err != nil {
		return out, err
	}

	actor, err = d.effectiveLocalMutationActorTx(ctx, tx, r.ProjectID, actor)
	if err != nil {
		return out, err
	}
	next, err := recurrence.Walk(r.RRule, r.DTStart, r.Timezone, afterKey)
	if err != nil {
		return out, fmt.Errorf("walk rrule: %w", err)
	}

	if next == nil {
		// Rule is exhausted — clear the cursor so consumers can derive
		// "exhausted" state from next_occurrence_key IS NULL. Only update when
		// the cursor was previously non-null to avoid spurious revision bumps.
		if r.NextOccurrenceKey != nil && *r.NextOccurrenceKey != "" {
			if _, err := tx.ExecContext(ctx,
				`UPDATE recurrences
				    SET next_occurrence_key = NULL,
				        revision             = revision + 1,
				        updated_at           = strftime('%Y-%m-%dT%H:%M:%fZ','now')
				  WHERE id = ?`, recurrenceID,
			); err != nil {
				return out, err
			}
		}
		return out, nil
	}
	nextKey := *next

	issueMetadata, err := crondb.ComposeRecurrenceIssueMetadata(
		jsontext.Value(r.TemplateMetadata), nextKey, r.Timezone,
	)
	if err != nil {
		return out, fmt.Errorf("compose recurrence issue metadata: %w", err)
	}

	newUID, err := katauid.New()
	if err != nil {
		return out, fmt.Errorf("generate uid: %w", err)
	}
	newShortID, err := assignShortIDIn(ctx, tx, []int64{r.ProjectID}, newUID, shortid.MinLength)
	if err != nil {
		return out, fmt.Errorf("assign short_id: %w", err)
	}
	createdAt := time.Now().UTC().Format(sqliteTimeFormat)

	_, err = tx.ExecContext(ctx, `
		INSERT INTO issues
		  (uid, project_id, short_id, title, body, status,
		   owner, priority, author, metadata, revision,
		   recurrence_id, occurrence_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
		newUID, r.ProjectID, newShortID, r.TemplateTitle, r.TemplateBody,
		r.TemplateOwner, r.TemplatePriority, actor, string(issueMetadata),
		r.ID, nextKey, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return d.handleMaterializeCollision(ctx, tx, r, projectName, nextKey, actor)
		}
		return out, err
	}

	var newIssueID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM issues WHERE uid = ?`, newUID,
	).Scan(&newIssueID); err != nil {
		return out, err
	}

	// Seed labels from template_labels.
	var labels []string
	_ = json.Unmarshal([]byte(r.TemplateLabels), &labels)
	// Defensive: stored template_labels may pre-date dedupe normalization
	// (e.g. imported JSONL). Normalize before insertion to avoid hitting the
	// (issue_id, label) PRIMARY KEY on the materialization tx.
	labels, err = crondb.NormalizeRecurrenceLabels(labels)
	if err != nil {
		return out, fmt.Errorf("normalize stored labels: %w", err)
	}
	for _, lbl := range labels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO issue_labels (issue_id, label, author) VALUES (?, ?, ?)`,
			newIssueID, lbl, actor,
		); err != nil {
			return out, err
		}
	}

	// Advance recurrence cursor to the key strictly after nextKey.
	afterNext, err := recurrence.Walk(r.RRule, r.DTStart, r.Timezone, nextKey)
	if err != nil {
		return out, fmt.Errorf("walk after next: %w", err)
	}
	var nextNext *string
	if afterNext != nil {
		v := *afterNext
		nextNext = &v
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE recurrences
		    SET next_occurrence_key   = ?,
		        last_materialized_uid = ?,
		        revision              = revision + 1,
		        updated_at            = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		  WHERE id = ?`,
		nextNext, newUID, r.ID,
	); err != nil {
		return out, err
	}

	// Emit issue.created (with recurrence linkage) and recurrence.materialized.
	issueCreatedPayload, err := buildIssueCreatedPayload(db.IssueDocumentPayload{
		UID:           newUID,
		ShortID:       newShortID,
		Title:         r.TemplateTitle,
		Body:          r.TemplateBody,
		Author:        actor,
		Owner:         r.TemplateOwner,
		Priority:      r.TemplatePriority,
		Status:        "open",
		Metadata:      jsontext.Value(issueMetadata),
		Labels:        labels,
		CreatedAt:     createdAt,
		RecurrenceUID: r.UID,
		OccurrenceKey: nextKey,
	})
	if err != nil {
		return out, err
	}
	if _, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   r.ProjectID,
		ProjectName: projectName,
		IssueID:     &newIssueID,
		IssueUID:    &newUID,
		Type:        "issue.created",
		Actor:       actor,
		Payload:     string(issueCreatedPayload),
	}); err != nil {
		return out, err
	}

	matPayload, err := json.Marshal(map[string]string{
		"recurrence_uid": r.UID,
		"occurrence_key": nextKey,
		"issue_uid":      newUID,
	})
	if err != nil {
		return out, fmt.Errorf("marshal materialized payload: %w", err)
	}
	if _, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   r.ProjectID,
		ProjectName: projectName,
		IssueID:     &newIssueID,
		IssueUID:    &newUID,
		Type:        "recurrence.materialized",
		Actor:       actor,
		Payload:     string(matPayload),
	}); err != nil {
		return out, err
	}

	out.NewIssueID = newIssueID
	out.NewIssueUID = newUID
	out.OccurrenceKey = nextKey
	return out, nil
}

// handleMaterializeCollision handles the race where (recurrence_id, occurrence_key)
// already exists. It advances next_occurrence_key one step past the duplicate
// (or sets it to NULL when the rule is now exhausted) and emits
// recurrence.materialization_skipped. Returns a MaterializeNextOut with
// Skipped=true, or an error.
func (d *Store) handleMaterializeCollision(
	ctx context.Context, tx *sql.Tx, r db.Recurrence, projectName, nextKey, actor string,
) (db.MaterializeNextOut, error) {
	var out db.MaterializeNextOut

	var existingUID string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid FROM issues WHERE recurrence_id = ? AND occurrence_key = ?`,
		r.ID, nextKey,
	).Scan(&existingUID); err != nil {
		return out, err
	}

	// Advance cursor PAST nextKey so future materializations don't loop on the
	// duplicate. If afterNext is nil (exhausted), set NULL.
	afterNext, err := recurrence.Walk(r.RRule, r.DTStart, r.Timezone, nextKey)
	if err != nil {
		return out, fmt.Errorf("walk after conflict: %w", err)
	}
	var nextNext *string
	if afterNext != nil {
		v := *afterNext
		nextNext = &v
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE recurrences
		    SET last_materialized_uid = ?,
		        next_occurrence_key   = ?,
		        revision              = revision + 1,
		        updated_at            = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		  WHERE id = ?`,
		existingUID, nextNext, r.ID,
	); err != nil {
		return out, err
	}

	skipPayload, mErr := json.Marshal(map[string]string{
		"recurrence_uid":     r.UID,
		"occurrence_key":     nextKey,
		"existing_issue_uid": existingUID,
		"reason":             "already_exists",
	})
	if mErr != nil {
		return out, fmt.Errorf("marshal skipped payload: %w", mErr)
	}
	if _, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   r.ProjectID,
		ProjectName: projectName,
		Type:        "recurrence.materialization_skipped",
		Actor:       actor,
		Payload:     string(skipPayload),
	}); err != nil {
		return out, err
	}

	out.Skipped = true
	out.OccurrenceKey = nextKey
	out.NewIssueUID = existingUID
	return out, nil
}

// isUniqueConstraint reports whether err is a SQLite UNIQUE constraint violation.
func isUniqueConstraint(err error) bool {
	var coded sqliteCodeError
	if !errors.As(err, &coded) {
		return false
	}
	return coded.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
