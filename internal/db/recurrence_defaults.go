package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
)

// RecomputeInheritedRecurrencesTx recalculates inherited cursors atomically.
// updateSQL takes a cursor and recurrence ID in that order.
func RecomputeInheritedRecurrencesTx(ctx context.Context, tx *sql.Tx, defaultTimezone, updateSQL string) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.rrule, r.dtstart, r.fallback_timezone, r.last_materialized_uid, i.occurrence_key
FROM recurrences r LEFT JOIN issues i ON i.uid = r.last_materialized_uid AND i.recurrence_id = r.id
WHERE r.fallback_timezone IS NOT NULL AND r.deleted_at IS NULL`)
	if err != nil {
		return err
	}
	type cursor struct {
		id   int64
		next *string
	}
	var cursors []cursor
	for rows.Next() {
		var id int64
		var rule, start, fallback string
		var lastUID, last *string
		if err := rows.Scan(&id, &rule, &start, &fallback, &lastUID, &last); err != nil {
			_ = rows.Close()
			return err
		}
		if lastUID != nil && last == nil {
			_ = rows.Close()
			return fmt.Errorf("recurrence %d: last materialized issue is missing", id)
		}
		next, err := RecomputeRecurrenceCursor(rule, start, cmp.Or(defaultTimezone, fallback, "UTC"), last)
		if err != nil {
			_ = rows.Close()
			return err
		}
		cursors = append(cursors, cursor{id, next})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, cursor := range cursors {
		if _, err := tx.ExecContext(ctx, updateSQL, cursor.next, cursor.id); err != nil {
			return err
		}
	}
	return nil
}
