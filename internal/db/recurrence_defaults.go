package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
)

const RecurrenceUIResetScope = "recurrences"

// RecomputeInheritedRecurrencesTx recalculates inherited cursors atomically.
func RecomputeInheritedRecurrencesTx(ctx context.Context, tx *sql.Tx, defaultTimezone, updateSQL, issueSQL string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.rrule, r.dtstart, r.fallback_timezone, r.timezone, r.last_materialized_uid, i.occurrence_key, r.next_occurrence_key, i.metadata, i.status, i.deleted_at
FROM recurrences r LEFT JOIN issues i ON i.uid = r.last_materialized_uid AND i.recurrence_id = r.id
WHERE r.fallback_timezone IS NOT NULL AND r.deleted_at IS NULL`)
	if err != nil {
		return false, err
	}
	type cursor struct {
		id       int64
		next     *string
		zone     string
		issueUID *string
		metadata jsontext.Value
	}
	var cursors []cursor
	for rows.Next() {
		var c cursor
		var rule, start, fallback, oldZone string
		var lastUID, last, metadata, status, deleted *string
		if err := rows.Scan(&c.id, &rule, &start, &fallback, &oldZone, &lastUID, &last, &c.next, &metadata, &status, &deleted); err != nil {
			_ = rows.Close()
			return false, err
		}
		c.zone = cmp.Or(defaultTimezone, fallback, "UTC")
		if lastUID == nil || last != nil {
			c.next, err = RecomputeRecurrenceCursor(rule, start, c.zone, last)
			if err != nil {
				_ = rows.Close()
				return false, err
			}
		}
		if oldZone != c.zone && last != nil && metadata != nil && status != nil && *status == "open" && deleted == nil {
			c.metadata, err = recomputeIssueMetadata(*metadata, oldZone, c.zone)
			if err != nil {
				_ = rows.Close()
				return false, err
			}
			if c.metadata != nil {
				c.issueUID = lastUID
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
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || count > 0
		if c.issueUID != nil {
			if _, err := tx.ExecContext(ctx, issueSQL, string(c.metadata), *c.issueUID); err != nil {
				return false, err
			}
			changed = true
		}
	}
	return changed, nil
}

func recomputeIssueMetadata(metadata, oldZone, newZone string) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(metadata), &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, nil
	}
	if current, ok := StringValue(fields["timezone"]); !ok || current != oldZone {
		return nil, nil
	}
	value, err := json.Marshal(newZone)
	if err != nil {
		return nil, err
	}
	fields["timezone"] = value
	return json.Marshal(fields)
}
