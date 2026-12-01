package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// FederationClockRecoveryKey holds IDs of skipped events with future clocks.
const FederationClockRecoveryKey = "federation_clock_recovery"

type federationClockRecovery struct {
	EventIDs []int64 `json:"event_ids"`
}

func parseFederationClockRecovery(value string) (federationClockRecovery, error) {
	var recovery federationClockRecovery
	if err := json.Unmarshal([]byte(value), &recovery, json.RejectUnknownMembers(true)); err != nil {
		return recovery, fmt.Errorf("invalid federation clock recovery: %w", err)
	}
	if len(recovery.EventIDs) == 0 {
		return recovery, errors.New("invalid federation clock recovery event IDs")
	}
	for _, id := range recovery.EventIDs {
		if id <= 0 {
			return recovery, errors.New("invalid federation clock recovery event ID")
		}
	}
	return recovery, nil
}

type federationClockQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type federationClockWriter interface {
	federationClockQueryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// RecordFederationClockRecovery records unacknowledged local events with future clocks at skip time.
func RecordFederationClockRecovery(ctx context.Context, tx federationClockWriter, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.id FROM events e
JOIN projects p ON p.id=e.project_id
WHERE e.origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid')
  AND e.hlc_physical_ms>$1
  AND NOT (
    e.type IN (`+FederationPushEventTypesSQL()+`)
    AND EXISTS (
    SELECT 1 FROM federation_bindings b
    WHERE b.project_id=e.project_id AND b.push_cursor_event_id>=e.id
    )
  )
  AND NOT EXISTS (
    SELECT 1 FROM meta ack
    WHERE ack.key=$2 || p.uid || '.' || e.uid AND ack.value='1'
  )`, now.UnixMilli(), FederationAcknowledgedEventPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationClockRecoveryKey).Scan(&previous)
	if err == nil {
		recovery, err := parseFederationClockRecovery(previous)
		if err != nil {
			return err
		}
		ids = append(ids, recovery.EventIDs...)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if err := excludeFederationClockEvents(ctx, tx, ids); err != nil {
		return err
	}
	value, err := json.Marshal(federationClockRecovery{EventIDs: ids})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, FederationClockRecoveryKey, string(value))
	return err
}

// RestoreFederationClockRecovery rebuilds the local clock index after a full restore.
func RestoreFederationClockRecovery(ctx context.Context, tx federationClockWriter) error {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationClockRecoveryKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	recovery, err := parseFederationClockRecovery(value)
	if err != nil {
		return err
	}
	return excludeFederationClockEvents(ctx, tx, recovery.EventIDs)
}

func excludeFederationClockEvents(ctx context.Context, tx federationClockWriter, ids []int64) error {
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := make([]any, len(chunk))
		placeholders := make([]string, len(chunk))
		for i, id := range chunk {
			args[i] = id
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE events SET hlc_excluded=1 WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// LatestEventHLC reads the latest clock outside the skipped event set.
func LatestEventHLC(ctx context.Context, q federationClockQueryer) (EventHLCTimestamp, error) {
	var clock EventHLCTimestamp
	err := q.QueryRowContext(ctx, `SELECT hlc_physical_ms,hlc_counter FROM events WHERE hlc_excluded=0 ORDER BY hlc_physical_ms DESC,hlc_counter DESC LIMIT 1`).Scan(&clock.PhysicalMS, &clock.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return EventHLCTimestamp{}, nil
	}
	return clock, err
}
