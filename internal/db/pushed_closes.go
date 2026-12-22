package db

import (
	"context"
	"database/sql"
	"errors"
)

// PushedCloses tracks fresh transitions before federation rebuilds the issue rows.
type PushedCloses struct {
	actors   map[string]string
	order    []string
	reopened map[string]bool
}

// Observe records only closes that can advance a local rule.
func (c *PushedCloses) Observe(ctx context.Context, tx *sql.Tx, projectID int64, kind string, issueUID *string, actor string) error {
	if issueUID == nil {
		return nil
	}
	uid := *issueUID
	switch kind {
	case "issue.reopened":
		if c.reopened == nil {
			c.reopened = make(map[string]bool)
		}
		c.reopened[uid] = true
		return nil
	case "issue.closed":
	default:
		return nil
	}
	if _, seen := c.actors[uid]; !seen {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM issues WHERE project_id=$1 AND uid=$2 AND recurrence_id IS NOT NULL`, projectID, uid).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if status == "closed" && !c.reopened[uid] {
			return nil
		}
		if c.actors == nil {
			c.actors = make(map[string]string)
		}
		c.order = append(c.order, uid)
	}
	c.actors[uid] = actor
	return nil
}

// Materialize advances each rule only if the applied close won the batch.
func (c *PushedCloses) Materialize(ctx context.Context, tx *sql.Tx, next func(context.Context, *sql.Tx, int64, string, string) (MaterializeNextOut, error), after func(context.Context, *sql.Tx, int64) ([]Event, error)) ([]Event, error) {
	if len(c.order) == 0 {
		return nil, nil
	}
	var cursor int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events`).Scan(&cursor); err != nil {
		return nil, err
	}
	for _, uid := range c.order {
		var id int64
		var key string
		err := tx.QueryRowContext(ctx, `SELECT recurrence_id, occurrence_key FROM issues WHERE uid=$1 AND deleted_at IS NULL AND status='closed' AND closed_reason='done' AND recurrence_id IS NOT NULL AND occurrence_key IS NOT NULL`, uid).Scan(&id, &key)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := next(WithoutEventTeammate(ctx), tx, id, key, c.actors[uid]); err != nil {
			return nil, err
		}
	}
	return after(ctx, tx, cursor)
}
