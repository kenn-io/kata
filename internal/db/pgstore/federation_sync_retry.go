package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const federationSyncRetriesKey = "federation_sync_retries"

// SaveFederationSyncRetries writes the runner leader's holds on the session that
// holds the runner lock. Empty data removes the holds. The connection's
// statement_timeout bounds a slow write.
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
		_, err = conn.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationSyncRetriesKey, string(data))
	}
	if err != nil {
		return fmt.Errorf("write postgres federation sync retries: %w", err)
	}
	return nil
}

// FederationSyncRetries returns the saved holds while any session holds the
// runner lock, and nil otherwise. A new leader replaces the previous leader's
// row with its first save.
//
// The daemon that holds the lease reads its holds in memory, so it gets nothing
// here, which keeps a failing save from leaving its own old row on screen.
func (s *Store) FederationSyncRetries(ctx context.Context) ([]byte, error) {
	if s.federationLease.conn.Load() != nil {
		return nil, nil
	}
	var value string
	err := s.QueryRowContext(ctx, `SELECT m.value FROM meta m
		WHERE m.key=$2 AND EXISTS (SELECT 1 FROM pg_catalog.pg_locks l WHERE `+federationRunnerLockMatch+`)`,
		"kata:federation:runner:"+s.schema, federationSyncRetriesKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read postgres federation sync retries: %w", mapSQLError(err, nil))
	}
	// A status request that began before this daemon became leader can finish
	// after it saved and cleared a hold whose empty save failed.
	if s.federationLease.conn.Load() != nil {
		return nil, nil
	}
	return []byte(value), nil
}
