package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
)

// AdvancePushedCloses advances a local rule only when a newly inserted close
// won the status fold for its latest occurrence.
func AdvancePushedCloses(ctx context.Context, tx *sql.Tx, projectID int64, closes []FoldEvent,
	load func(context.Context, *sql.Tx, int64, []string) ([]FoldEvent, error),
	next func(context.Context, *sql.Tx, int64, string, bool, string) (MaterializeNextOut, error),
	after func(context.Context, *sql.Tx, int64) ([]Event, error),
) ([]Event, error) {
	type occurrence struct {
		id  int64
		key string
	}
	eligible := make(map[string]occurrence)
	scope := make([]string, 0, len(closes))
	for _, close := range closes {
		var id int64
		var key string
		err := tx.QueryRowContext(ctx, `
			SELECT i.recurrence_id, i.occurrence_key FROM issues i
			WHERE i.project_id=$1 AND i.uid=$2 AND i.deleted_at IS NULL
			  AND i.status='closed' AND i.closed_reason='done'
			  AND i.recurrence_id IS NOT NULL AND i.occurrence_key IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM issues newer WHERE newer.recurrence_id=i.recurrence_id AND newer.occurrence_key > i.occurrence_key)`, projectID, close.IssueUID).Scan(&id, &key)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		eligible[close.IssueUID] = occurrence{id, key}
		scope = append(scope, close.IssueUID)
	}
	if len(scope) == 0 {
		return nil, nil
	}
	events, err := load(ctx, tx, projectID, scope)
	if err != nil {
		return nil, err
	}
	// A snapshot can supply the stored reason, so read each close's own.
	done := make(map[string]bool)
	for _, event := range events {
		var payload struct {
			Reason string `json:"reason"`
		}
		if event.Type == "issue.closed" && json.Unmarshal(event.Payload, &payload) == nil {
			done[event.UID] = payload.Reason == "done"
		}
	}
	issues := FoldEvents(events).Issues
	var cursor int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events`).Scan(&cursor); err != nil {
		return nil, err
	}
	for _, close := range closes {
		task, ok := eligible[close.IssueUID]
		if !ok || !done[close.UID] || issues[close.IssueUID].StatusIntentUID != close.UID {
			continue
		}
		if _, err := next(WithoutEventTeammate(ctx), tx, task.id, task.key, true, close.Actor); err != nil {
			return nil, err
		}
	}
	return after(ctx, tx, cursor)
}
