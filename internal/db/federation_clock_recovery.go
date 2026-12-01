package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

// FederationClockRecoveryKey holds the installation's skipped-clock boundary.
const FederationClockRecoveryKey = "federation_clock_recovery"

type federationClockRecovery struct {
	EventID   int64 `json:"event_id"`
	CeilingMS int64 `json:"ceiling_ms"`
}

// ParseFederationClockRecovery validates and returns a recorded skip boundary.
func ParseFederationClockRecovery(value string) (int64, int64, error) {
	var recovery federationClockRecovery
	if err := json.Unmarshal([]byte(value), &recovery, json.RejectUnknownMembers(true)); err != nil {
		return 0, 0, fmt.Errorf("invalid federation clock recovery: %w", err)
	}
	if recovery.EventID <= 0 || recovery.CeilingMS <= 0 {
		return 0, 0, errors.New("invalid federation clock recovery boundary")
	}
	return recovery.EventID, recovery.CeilingMS, nil
}

type federationClockQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type federationClockWriter interface {
	federationClockQueryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// RecordFederationClockRecovery records an operator's skip when local clocks are ahead.
func RecordFederationClockRecovery(ctx context.Context, tx federationClockWriter, now time.Time) error {
	ceiling := now.Add(MaxFederationEventClockAhead).UnixMilli()
	var eventID int64
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0), EXISTS(SELECT 1 FROM events WHERE origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid') AND hlc_physical_ms>$1) FROM events`, ceiling).Scan(&eventID, &found); err != nil {
		return err
	}
	if !found {
		return nil
	}
	value, err := json.Marshal(federationClockRecovery{EventID: eventID, CeilingMS: ceiling})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, FederationClockRecoveryKey, string(value))
	return err
}

// LatestEventHLC reads the latest clock, excluding local events covered by a skip.
func LatestEventHLC(ctx context.Context, q federationClockQueryer) (EventHLCTimestamp, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationClockRecoveryKey).Scan(&value)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return EventHLCTimestamp{}, err
	}
	var clock EventHLCTimestamp
	if errors.Is(err, sql.ErrNoRows) {
		err = q.QueryRowContext(ctx, `SELECT hlc_physical_ms,hlc_counter FROM events ORDER BY hlc_physical_ms DESC,hlc_counter DESC LIMIT 1`).Scan(&clock.PhysicalMS, &clock.Counter)
	} else {
		eventID, ceiling, parseErr := ParseFederationClockRecovery(value)
		if parseErr != nil {
			return EventHLCTimestamp{}, parseErr
		}
		err = q.QueryRowContext(ctx, `SELECT hlc_physical_ms,hlc_counter FROM events WHERE NOT (origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid') AND id<=$1 AND hlc_physical_ms>$2) ORDER BY hlc_physical_ms DESC,hlc_counter DESC LIMIT 1`, eventID, ceiling).Scan(&clock.PhysicalMS, &clock.Counter)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return EventHLCTimestamp{}, nil
	}
	return clock, err
}
