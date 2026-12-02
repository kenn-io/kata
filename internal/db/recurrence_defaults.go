package db

import (
	"cmp"
	"context"
	"database/sql"
	"strconv"
)

const RecurrenceUIResetKey = "recurrence_ui_reset"

// RecurrenceUIResetCursorTx returns the stored cursor floor after replay.
func RecurrenceUIResetCursorTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var cursor int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN key=$1 THEN CAST(value AS BIGINT) END),0) FROM meta`, RecurrenceUIResetKey).Scan(&cursor)
	return cursor, err
}

// RecordRecurrenceUIResetTx publishes a reserved event cursor with the update.
func RecordRecurrenceUIResetTx(ctx context.Context, tx *sql.Tx, cursor int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, RecurrenceUIResetKey, strconv.FormatInt(cursor, 10))
	return err
}

// RecomputeInheritedRecurrencesTx recalculates inherited cursors atomically.
// updateSQL takes a cursor, effective zone and recurrence ID in that order.
func RecomputeInheritedRecurrencesTx(ctx context.Context, tx *sql.Tx, defaultTimezone, updateSQL string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.rrule, r.dtstart, r.fallback_timezone, r.last_materialized_uid, i.occurrence_key, r.next_occurrence_key
FROM recurrences r LEFT JOIN issues i ON i.uid = r.last_materialized_uid AND i.recurrence_id = r.id
WHERE r.fallback_timezone IS NOT NULL AND r.deleted_at IS NULL`)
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
		var id int64
		var rule, start, fallback string
		var lastUID, last, next *string
		if err := rows.Scan(&id, &rule, &start, &fallback, &lastUID, &last, &next); err != nil {
			_ = rows.Close()
			return false, err
		}
		zone := cmp.Or(defaultTimezone, fallback, "UTC")
		if lastUID == nil || last != nil {
			next, err = RecomputeRecurrenceCursor(rule, start, zone, last)
			if err != nil {
				_ = rows.Close()
				return false, err
			}
		}
		cursors = append(cursors, cursor{id, next, zone})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	changed := false
	for _, cursor := range cursors {
		result, err := tx.ExecContext(ctx, updateSQL, cursor.next, cursor.zone, cursor.id)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || count > 0
	}
	return changed, nil
}
