package db

import (
	"context"
	"database/sql"
	"errors"
)

// FederationCheckEvent identifies a previously sent event and its issue.
type FederationCheckEvent struct {
	ID       int64
	EventUID string
	IssueUID string
}

// FederationKeptIssueSummary describes local-only edits on an issue.
type FederationKeptIssueSummary struct {
	IssueUID  string
	ShortID   string
	Title     string
	EditCount int64
}

// FederationKeptIssues groups local-only edits by issue.
func FederationKeptIssues(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64) ([]FederationKeptIssueSummary, error) {
	rows, err := q.QueryContext(ctx, `SELECT i.uid,i.short_id,i.title,COUNT(*) FROM events e JOIN projects p ON p.id=e.project_id JOIN meta m ON m.key=$1 || p.uid || '.' || e.uid AND m.value='local' JOIN issues i ON i.uid=e.issue_uid WHERE e.project_id=$2 GROUP BY i.uid,i.short_id,i.title ORDER BY i.short_id`, FederationAcknowledgedEventPrefix, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var issues []FederationKeptIssueSummary
	for rows.Next() {
		var issue FederationKeptIssueSummary
		if err := rows.Scan(&issue.IssueUID, &issue.ShortID, &issue.Title, &issue.EditCount); err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

// HasFederationHeldCursor reports whether this project previously left a hub.
func HasFederationHeldCursor(ctx context.Context, q moveQuery, projectUID string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, FederationHeldCursorPrefix+projectUID).Scan(&found)
	return found, err
}

// CheckFederationIngestEvents finds events absent from this hub, excluding purged issues.
func CheckFederationIngestEvents(ctx context.Context, q moveQuery, p FederationIngestParams) (*[]string, error) {
	if p.CheckEvents == nil {
		return nil, nil
	}
	missing := make([]string, 0)
	for _, e := range p.CheckEvents {
		var exists bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE uid=$1 AND origin_instance_uid=$2) OR ($3<>'' AND EXISTS(SELECT 1 FROM purge_log WHERE issue_uid=$3))`, e.EventUID, p.SpokeInstanceUID, e.IssueUID).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if !exists {
			missing = append(missing, e.EventUID)
		}
	}
	return &missing, nil
}

// FederationRejoinEvents pages events previously sent by this instance.
func FederationRejoinEvents(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID int64, origin string, afterID int64, limit int) (bool, []FederationCheckEvent, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT m.value FROM meta m JOIN projects p ON m.key=$1 || p.uid WHERE p.id=$2`, FederationRejoinCheckPrefix, projectID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if state != "pending" {
		return false, nil, nil
	}
	//nolint:gosec // The event type list is fixed; all other values are bound.
	rows, err := q.QueryContext(ctx, `SELECT e.id,e.uid,COALESCE(e.issue_uid,'') FROM events e JOIN projects p ON p.id=e.project_id JOIN federation_bindings b ON b.project_id=e.project_id LEFT JOIN meta m ON m.key=$1 || p.uid || '.' || e.uid WHERE e.project_id=$2 AND e.origin_instance_uid=$3 AND e.id>$4 AND e.type IN (`+FederationPushEventTypesSQL()+`) AND (e.id<=b.push_cursor_event_id OR m.value='1') AND (m.value IS NULL OR m.value='1') ORDER BY e.id LIMIT $5`, FederationAcknowledgedEventPrefix, projectID, origin, afterID, limit)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FederationCheckEvent
	for rows.Next() {
		var e FederationCheckEvent
		if err := rows.Scan(&e.ID, &e.EventUID, &e.IssueUID); err != nil {
			return false, nil, err
		}
		events = append(events, e)
	}
	return true, events, rows.Err()
}

// ReopenFederationPushEventsTx reopens missing events and preserves acknowledgements.
func ReopenFederationPushEventsTx(ctx context.Context, tx *sql.Tx, projectID int64, events []FederationCheckEvent, missing map[string]bool) (int64, error) {
	var cursor int64
	if err := tx.QueryRowContext(ctx, `SELECT push_cursor_event_id FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&cursor); err != nil {
		return 0, err
	}
	first := int64(0)
	for _, e := range events {
		if missing[e.EventUID] && (first == 0 || e.ID < first) {
			first = e.ID
		}
	}
	if first != 0 {
		for _, e := range events {
			if missing[e.EventUID] {
				if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2) || '.' || $3 AND value='1'`, FederationAcknowledgedEventPrefix, projectID, e.EventUID); err != nil {
					return 0, err
				}
			} else if e.ID >= first {
				if err := RecordFederationAcknowledgedEvents(ctx, tx, projectID, []string{e.EventUID}); err != nil {
					return 0, err
				}
			}
		}
		cursor = min(cursor, first-1)
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET push_cursor_event_id=$1 WHERE project_id=$2`, cursor, projectID); err != nil {
			return 0, err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE meta SET value='done' WHERE key=$1 || (SELECT uid FROM projects WHERE id=$2) AND value='pending'`, FederationRejoinCheckPrefix, projectID)
	return cursor, err
}
