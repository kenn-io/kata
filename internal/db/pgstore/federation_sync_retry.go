package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
)

const federationSyncRetriesKey = "federation_sync_retries"

// SaveFederationSyncRetries writes the runner leader's holds on the session that
// holds the runner lock, stamping that session's pid in the same statement so
// the pid always names the lock holder. Empty data removes the holds. The
// connection's statement_timeout bounds a slow write.
func (s *Store) SaveFederationSyncRetries(ctx context.Context, data []byte) error {
	s.federationLease.mu.Lock()
	defer s.federationLease.mu.Unlock()
	conn := s.federationLease.conn.Load()
	if conn == nil {
		return errors.New("postgres federation runner lease is not held")
	}
	var err error
	if len(data) == 0 {
		_, err = conn.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, federationSyncRetriesKey)
	} else {
		_, err = conn.ExecContext(ctx, `INSERT INTO meta(key,value)
			VALUES($1, pg_catalog.jsonb_set($2::jsonb, '{pid}', pg_catalog.to_jsonb(pg_catalog.pg_backend_pid()))::text)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationSyncRetriesKey, string(data))
	}
	if err != nil {
		return fmt.Errorf("write postgres federation sync retries: %w", err)
	}
	return nil
}

// FederationSyncRetries returns the saved holds while the session that wrote
// them still holds the runner lock, and nil otherwise: no row, no runner, a
// different runner, or a value this reader cannot parse. A dead writer's row
// stays in meta until the next leader saves a change; if that leader's session
// gets the dead writer's exact pid (also possible after a PostgreSQL restart),
// the old holds show until it stops. That is accepted.
//
// The daemon that holds the lease reads its holds in memory, so it gets nothing
// here, which keeps a failing save from leaving its own old row on screen.
// On another daemon, a save that keeps failing can leave an old hint until the
// next successful save.
func (s *Store) FederationSyncRetries(ctx context.Context) ([]byte, error) {
	if s.federationLease.conn.Load() != nil {
		return nil, nil
	}
	var value string
	var pid sql.NullInt64
	err := s.QueryRowContext(ctx, `SELECT m.value, l.pid
		FROM meta m
		LEFT JOIN pg_catalog.pg_locks l ON `+federationRunnerLockMatch+`
		WHERE m.key=$2`, "kata:federation:runner:"+s.schema, federationSyncRetriesKey).Scan(&value, &pid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read postgres federation sync retries: %w", mapSQLError(err, nil))
	}
	// A status request that began before this daemon became leader can finish
	// after it saved and cleared a hold whose empty save failed.
	if s.federationLease.conn.Load() != nil || !pid.Valid {
		return nil, nil
	}
	var stamp struct {
		PID int64 `json:"pid"`
	}
	if json.Unmarshal([]byte(value), &stamp) != nil || stamp.PID != pid.Int64 {
		return nil, nil
	}
	return []byte(value), nil
}
