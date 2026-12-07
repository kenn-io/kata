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
	"go.kenn.io/kata/internal/metadata"
)

// ListDueNotificationIssueIDs returns live open issues that may be due at now
// or hold an automatic inbox entry that may need cleanup. Enabled spokes are
// projections of their hub and never originate these writes.
func (d *Store) ListDueNotificationIssueIDs(ctx context.Context, now time.Time) ([]int64, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT i.id
		  FROM issues i
		  JOIN projects p ON p.id = i.project_id
		  LEFT JOIN federation_bindings fb ON fb.project_id = p.id
		 WHERE i.deleted_at IS NULL
		   AND p.deleted_at IS NULL
		   AND i.status = 'open'
		   AND NOT (COALESCE(fb.enabled, 0) = 1 AND fb.role = 'spoke')
		   AND (
			 (json_type(i.metadata, '$.scheduled_on') = 'text'
			  AND CASE WHEN substr(json_extract(i.metadata, '$.scheduled_on'), 11, 1) = 'T'
			    THEN json_extract(i.metadata, '$.scheduled_on') ELSE substr(json_extract(i.metadata, '$.scheduled_on'), 1, 10) END <= ?)
			 OR (json_type(i.metadata, '$.deadline_on') = 'text'
			  AND CASE WHEN substr(json_extract(i.metadata, '$.deadline_on'), 11, 1) = 'T'
			    THEN json_extract(i.metadata, '$.deadline_on') ELSE substr(json_extract(i.metadata, '$.deadline_on'), 1, 10) END <= ?)
			 OR EXISTS (
				 SELECT 1 FROM json_each(i.metadata) entry
				  WHERE entry.key LIKE 'notify.%'
				    AND CASE WHEN entry.type = 'object' THEN json_extract(entry.value, '$.from') END = 'system'
			 )
			 OR (json_extract(i.metadata, '$.notify_on_unblock') = 1
			  AND EXISTS (SELECT 1 FROM links l WHERE l.type = 'blocks' AND l.to_issue_id = i.id)
			  AND NOT EXISTS (
				 SELECT 1 FROM links l
				   JOIN issues blocker ON blocker.id = l.from_issue_id
				   JOIN projects bp ON bp.id = blocker.project_id
				  WHERE l.type = 'blocks' AND l.to_issue_id = i.id
				    AND blocker.status = 'open' AND blocker.deleted_at IS NULL AND bp.deleted_at IS NULL
			 ))
		   )
		 ORDER BY i.id`, metadata.ScheduleDueCutoff(now), metadata.ScheduleDueCutoff(now))
	if err != nil {
		return nil, fmt.Errorf("list due notification issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan due notification issue: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ReconcileDueNotification atomically rereads one issue, plans an ordinary
// notify.* metadata patch from its dates and event history, and emits the same
// metadata event as a manual patch. A newly reached scheduled_on value is also
// recorded as issue.scheduled_reached, whether or not the inbox slot is free.
func (d *Store) ReconcileDueNotification(ctx context.Context, in db.ReconcileDueNotificationIn) (db.ReconcileDueNotificationOut, error) {
	attempt := 0
	return retryWrite1(ctx, d, func() (db.ReconcileDueNotificationOut, error) {
		attempt++
		return d.reconcileDueNotification(ctx, in, attempt > 1)
	})
}

func (d *Store) reconcileDueNotification(ctx context.Context, in db.ReconcileDueNotificationIn, lockBeforePreparation bool) (db.ReconcileDueNotificationOut, error) {
	var out db.ReconcileDueNotificationOut
	txCtx := ctx
	if !lockBeforePreparation {
		txCtx = withOptimisticWrite(ctx)
	}
	tx, err := d.BeginTx(txCtx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, recurrenceTimezone, err := scanScheduledIssue(ctx, tx.QueryRowContext(ctx,
		scheduledIssueSelect+` WHERE i.id = ? AND i.deleted_at IS NULL AND p.deleted_at IS NULL`, in.IssueID))
	if err != nil {
		return out, err
	}
	if issue.Status != "open" {
		return commitDueNotification(tx, out)
	}
	enabledSpoke, err := enabledSpokeProjectTx(ctx, tx, issue.ProjectID)
	if err != nil {
		return out, err
	}
	if enabledSpoke {
		return commitDueNotification(tx, out)
	}

	history, err := issueMetadataHistoryTx(ctx, tx, issue.ID, issue.UID)
	if err != nil {
		return out, err
	}
	owner := ""
	if issue.Owner != nil {
		owner = *issue.Owner
	}
	scheduledTimezone := scheduleDefaultTimezone(recurrenceTimezone, in.DefaultTimezone)
	var reached *db.IssuePlanningDate
	if floor := in.ScheduledReachedFloor; floor != nil {
		if reached, err = db.PlanScheduledReached(jsontext.Value(issue.Metadata), in.Now, *floor, scheduledTimezone, history); err != nil {
			return out, err
		}
	}
	var unblocked db.Unblocked
	if db.NotifyOnUnblock(jsontext.Value(issue.Metadata)) {
		if unblocked, err = unblockedByTx(ctx, tx, issue.ID, issue.ProjectID); err != nil {
			return out, err
		}
	}
	patch, err := db.PlanDueNotification(
		jsontext.Value(issue.Metadata), owner, issue.Author, in.Now,
		in.DefaultTimezone, scheduledTimezone, history, unblocked,
	)
	if err != nil {
		// The reached event needs no recipient, so record it regardless.
		out.NotificationErr, patch = err, nil
	}
	if len(patch) == 0 && reached == nil {
		return commitDueNotification(tx, out)
	}
	var projectName string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, issue.ProjectID).Scan(&projectName); err != nil {
		return out, fmt.Errorf("read due notification project: %w", err)
	}
	if reached != nil {
		payload, err := json.Marshal(reached)
		if err != nil {
			return out, fmt.Errorf("marshal scheduled reached event: %w", err)
		}
		event, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: issue.ProjectID, ProjectName: projectName, IssueID: &issue.ID,
			Type: db.ScheduledReachedEventType, Actor: db.SystemActor, Payload: string(payload),
		})
		if err != nil {
			return out, err
		}
		out.Reached = &event
		out.Changed = true
	}
	if len(patch) == 0 {
		return commitDueNotification(tx, out)
	}
	for key, raw := range patch {
		if err := metadata.Validate(metadata.IssueRegistry, key, raw); err != nil {
			return out, fmt.Errorf("validate %q: %w", key, err)
		}
	}
	newBlob, err := db.ApplyMetadataPatch(jsontext.Value(issue.Metadata), patch)
	if err != nil {
		return out, fmt.Errorf("apply due notification patch: %w", err)
	}
	diff, err := metadata.Diff(jsontext.Value(issue.Metadata), newBlob)
	if err != nil {
		return out, fmt.Errorf("compute due notification diff: %w", err)
	}
	if len(diff) == 0 {
		return commitDueNotification(tx, out)
	}

	newRevision := issue.Revision + 1
	timestamp := nowTimestamp()
	if _, err := tx.ExecContext(ctx, `
		UPDATE issues
		   SET metadata = ?, revision = ?, updated_at = ?
		 WHERE id = ?`, string(newBlob), newRevision, timestamp, issue.ID); err != nil {
		return out, fmt.Errorf("update due notification metadata: %w", err)
	}
	payload, err := marshalIssueMetadataUpdatePayload(diff, newRevision, timestamp)
	if err != nil {
		return out, fmt.Errorf("marshal due notification event: %w", err)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: issue.ProjectID, ProjectName: projectName, IssueID: &issue.ID,
		Type: "issue.metadata_updated", Actor: db.SystemActor, Payload: string(payload),
	})
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Event = &event
	out.Changed = true
	return out, nil
}

func commitDueNotification(tx *sql.Tx, out db.ReconcileDueNotificationOut) (db.ReconcileDueNotificationOut, error) {
	if err := tx.Commit(); err != nil {
		return out, err
	}
	return out, nil
}

func enabledSpokeProjectTx(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var role string
	var enabled int
	err := tx.QueryRowContext(ctx,
		`SELECT role, enabled FROM federation_bindings WHERE project_id = ?`, projectID,
	).Scan(&role, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check due notification federation role: %w", err)
	}
	return enabled == 1 && role == string(db.FederationRoleSpoke), nil
}

// unblockedBySQL lists every blocker of one issue with the latest local event
// that closed it, deleted it, or archived its project. Closing and deleting
// events are those of db.FoldStatusWriterEventTypes, the set the fold reads
// status and deleted_at from: an issue.closed event, or a status writer whose
// payload sets status closed; an issue.soft_deleted event, or a status writer
// whose payload sets a non-null deleted_at. A subquery runs only for a state
// the blocker is in. It applies the ready-queue predicate without actor
// authorization because the sweeper runs as the system. Events match by issue
// id, or by uid for an event ingested without a local issue row.
var unblockedBySQL = strings.NewReplacer("{writers}", db.FoldStatusWriterSQLList()).Replace(`
	SELECT CASE WHEN blocker.project_id = ? THEN blocker.short_id ELSE bp.name || '#' || blocker.short_id END,
	       blocker.status <> 'open', blocker.deleted_at IS NOT NULL, bp.deleted_at IS NOT NULL,
	       COALESCE(CASE WHEN blocker.status <> 'open' THEN (SELECT MAX(e.id) FROM events e WHERE (e.type = 'issue.closed' OR (e.type IN ({writers}) AND json_extract(e.payload, '$.status') = 'closed')) AND (e.issue_id = blocker.id OR (e.issue_id IS NULL AND e.issue_uid = blocker.uid))) END, 0),
	       COALESCE(CASE WHEN blocker.deleted_at IS NOT NULL THEN (SELECT MAX(e.id) FROM events e WHERE (e.type = 'issue.soft_deleted' OR (e.type IN ({writers}) AND json_extract(e.payload, '$.deleted_at') IS NOT NULL)) AND (e.issue_id = blocker.id OR (e.issue_id IS NULL AND e.issue_uid = blocker.uid))) END, 0),
	       COALESCE(CASE WHEN bp.deleted_at IS NOT NULL THEN (SELECT MAX(e.id) FROM events e WHERE e.type = 'project.removed' AND e.project_id = bp.id) END, 0)
	  FROM links l
	  JOIN issues blocker ON blocker.id = l.from_issue_id
	  JOIN projects bp ON bp.id = blocker.project_id
	 WHERE l.type = 'blocks' AND l.to_issue_id = ?
	 ORDER BY blocker.id`)

// unblockedByTx returns the blocker that stopped blocking last, or the zero
// value when the issue has no blockers or any is still open.
func unblockedByTx(ctx context.Context, tx *sql.Tx, issueID, projectID int64) (db.Unblocked, error) {
	rows, err := tx.QueryContext(ctx, unblockedBySQL, projectID, issueID)
	if err != nil {
		return db.Unblocked{}, fmt.Errorf("read due notification blockers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var blockers []db.BlockerState
	for rows.Next() {
		var b db.BlockerState
		if err := rows.Scan(&b.Ref, &b.Closed, &b.Deleted, &b.Archived, &b.ClosedEvent, &b.DeletedEvent, &b.ArchiveEvent); err != nil {
			return db.Unblocked{}, fmt.Errorf("scan due notification blocker: %w", err)
		}
		blockers = append(blockers, b)
	}
	if err := rows.Err(); err != nil {
		return db.Unblocked{}, fmt.Errorf("read due notification blockers: %w", err)
	}
	return db.LastUnblocker(blockers), nil
}

func issueMetadataHistoryTx(ctx context.Context, tx *sql.Tx, issueID int64, issueUID string) ([]db.Event, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, uid, origin_instance_uid, type, actor, payload, hlc_physical_ms, hlc_counter, created_at
		  FROM events
		 WHERE (issue_id = ? OR (issue_id IS NULL AND issue_uid = ?))
		   AND type IN ('issue.created', 'issue.snapshot', 'issue.restated', 'issue.metadata_updated', 'issue.scheduled_reached', 'recurrence.materialized')
		 ORDER BY hlc_physical_ms, hlc_counter, origin_instance_uid, uid`, issueID, issueUID)
	if err != nil {
		return nil, fmt.Errorf("read due notification history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var history []db.Event
	for rows.Next() {
		var event db.Event
		if err := rows.Scan(&event.ID, &event.UID, &event.OriginInstanceUID, &event.Type, &event.Actor, &event.Payload,
			&event.HLCPhysicalMS, &event.HLCCounter, &event.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan due notification history: %w", err)
		}
		history = append(history, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read due notification history: %w", err)
	}
	return history, nil
}

// EnsureScheduledReachedFloor stores at as the reached-schedule floor on the
// first call and returns the stored floor on every call.
func (d *Store) EnsureScheduledReachedFloor(ctx context.Context, at time.Time) (time.Time, error) {
	var floor time.Time
	err := d.RetryTransient(ctx, func() error {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if floor, err = db.EnsureScheduledReachedFloorTx(ctx, tx, at); err != nil {
			return err
		}
		return tx.Commit()
	})
	return floor, err
}
