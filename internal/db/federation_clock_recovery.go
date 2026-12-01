package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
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
  )`, now.Add(MaxFederationEventClockAhead).UnixMilli(), FederationAcknowledgedEventPrefix)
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
	value, err := json.Marshal(federationClockRecovery{EventIDs: ids})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, FederationClockRecoveryKey, string(value))
	return err
}

// LatestEventHLC reads the latest clock outside the skipped event set.
func LatestEventHLC(ctx context.Context, q federationClockQueryer) (EventHLCTimestamp, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationClockRecoveryKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		var clock EventHLCTimestamp
		err = q.QueryRowContext(ctx, `SELECT hlc_physical_ms,hlc_counter FROM events ORDER BY hlc_physical_ms DESC,hlc_counter DESC LIMIT 1`).Scan(&clock.PhysicalMS, &clock.Counter)
		if errors.Is(err, sql.ErrNoRows) {
			return EventHLCTimestamp{}, nil
		}
		return clock, err
	}
	if err != nil {
		return EventHLCTimestamp{}, err
	}
	recovery, err := parseFederationClockRecovery(value)
	if err != nil {
		return EventHLCTimestamp{}, err
	}
	excluded := make(map[int64]struct{}, len(recovery.EventIDs))
	for _, id := range recovery.EventIDs {
		excluded[id] = struct{}{}
	}
	rows, err := q.QueryContext(ctx, `SELECT id,hlc_physical_ms,hlc_counter FROM events ORDER BY hlc_physical_ms DESC,hlc_counter DESC LIMIT $1`, len(recovery.EventIDs)+1)
	if err != nil {
		return EventHLCTimestamp{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var clock EventHLCTimestamp
		if err := rows.Scan(&id, &clock.PhysicalMS, &clock.Counter); err != nil {
			return EventHLCTimestamp{}, err
		}
		if _, ok := excluded[id]; !ok {
			return clock, nil
		}
	}
	return EventHLCTimestamp{}, rows.Err()
}
