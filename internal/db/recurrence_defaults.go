package db

import (
	"cmp"
	"context"
	"database/sql"
)

// RecurrenceUIResetScope identifies recurrence updates that require a UI refresh.
const RecurrenceUIResetScope = "recurrences"

// RecomputeInheritedRecurrencesTx recalculates inherited cursors atomically.
func RecomputeInheritedRecurrencesTx(ctx context.Context, tx *sql.Tx, defaultTimezone, updateSQL string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.rrule, r.dtstart, r.fallback_timezone, r.last_materialized_uid, i.occurrence_key, r.next_occurrence_key, r.deleted_at
FROM recurrences r LEFT JOIN issues i ON i.uid = r.last_materialized_uid AND i.recurrence_id = r.id
WHERE r.fallback_timezone IS NOT NULL`)
	if err != nil {
		return false, err
	}
	type cursor struct {
		id   int64
		next *string
		zone string
	}
	var cursors []cursor
	for rows.Next() {
		var c cursor
		var rule, start, fallback string
		var lastUID, last, deletedAt *string
		if err := rows.Scan(&c.id, &rule, &start, &fallback, &lastUID, &last, &c.next, &deletedAt); err != nil {
			_ = rows.Close()
			return false, err
		}
		c.zone = cmp.Or(defaultTimezone, fallback, "UTC")
		if deletedAt == nil && (lastUID == nil || last != nil) {
			c.next, err = RecomputeRecurrenceCursor(rule, start, c.zone, last)
			if err != nil {
				_ = rows.Close()
				return false, err
			}
		}
		cursors = append(cursors, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	changed := false
	for _, c := range cursors {
		result, err := tx.ExecContext(ctx, updateSQL, c.next, c.zone, c.id)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || n > 0
	}
	return changed, nil
}
