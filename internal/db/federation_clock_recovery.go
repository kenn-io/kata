package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/uid"
)

// FederationClockRecoveryKey holds the installation's skipped-clock boundaries.
const FederationClockRecoveryKey = "federation_clock_recovery"

type federationClockBoundary struct {
	OriginUID string `json:"origin_uid"`
	EventID   int64  `json:"event_id"`
	CeilingMS int64  `json:"ceiling_ms"`
}

type federationClockRecovery struct {
	Boundaries []federationClockBoundary `json:"boundaries"`
}

// ParseFederationClockRecovery validates recorded skip boundaries.
func ParseFederationClockRecovery(value string) error {
	_, err := parseFederationClockRecovery(value)
	return err
}

func parseFederationClockRecovery(value string) (federationClockRecovery, error) {
	var recovery federationClockRecovery
	if err := json.Unmarshal([]byte(value), &recovery, json.RejectUnknownMembers(true)); err != nil {
		return recovery, fmt.Errorf("invalid federation clock recovery: %w", err)
	}
	if len(recovery.Boundaries) == 0 {
		return recovery, errors.New("invalid federation clock recovery boundaries")
	}
	for _, boundary := range recovery.Boundaries {
		if !uid.Valid(boundary.OriginUID) || boundary.EventID <= 0 || boundary.CeilingMS <= 0 {
			return recovery, errors.New("invalid federation clock recovery boundary")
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

// RecordFederationClockRecovery records an operator's skip when local clocks are ahead.
func RecordFederationClockRecovery(ctx context.Context, tx federationClockWriter, now time.Time) error {
	ceiling := now.Add(MaxFederationEventClockAhead).UnixMilli()
	var eventID int64
	var origin string
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0), (SELECT value FROM meta WHERE key='instance_uid'), EXISTS(SELECT 1 FROM events WHERE origin_instance_uid=(SELECT value FROM meta WHERE key='instance_uid') AND hlc_physical_ms>$1) FROM events`, ceiling).Scan(&eventID, &origin, &found); err != nil {
		return err
	}
	if !found {
		return nil
	}
	var recovery federationClockRecovery
	var previous string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, FederationClockRecoveryKey).Scan(&previous)
	if err == nil {
		recovery, err = parseFederationClockRecovery(previous)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	recovery.Boundaries = append(recovery.Boundaries, federationClockBoundary{OriginUID: origin, EventID: eventID, CeilingMS: ceiling})
	value, err := json.Marshal(recovery)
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
	rows, err := q.QueryContext(ctx, `SELECT id,origin_instance_uid,hlc_physical_ms,hlc_counter FROM events ORDER BY hlc_physical_ms DESC,hlc_counter DESC`)
	if err != nil {
		return EventHLCTimestamp{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var origin string
		var clock EventHLCTimestamp
		if err := rows.Scan(&id, &origin, &clock.PhysicalMS, &clock.Counter); err != nil {
			return EventHLCTimestamp{}, err
		}
		excluded := false
		for _, boundary := range recovery.Boundaries {
			if origin == boundary.OriginUID && id <= boundary.EventID && clock.PhysicalMS > boundary.CeilingMS {
				excluded = true
				break
			}
		}
		if !excluded {
			return clock, nil
		}
	}
	return EventHLCTimestamp{}, rows.Err()
}
