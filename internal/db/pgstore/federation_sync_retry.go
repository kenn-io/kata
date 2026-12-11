package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
)

const federationSyncRetriesKey = "federation_sync_retries"

// federationSyncRetryStamp is the part of a saved value that names its writer.
type federationSyncRetryStamp struct {
	PID   int64  `json:"pid"`
	Token string `json:"token"`
}

// SaveFederationSyncRetries writes the runner leader's holds, stamping the lease
// session's pid and the lease's token so a reader can tell this lease's row from
// an earlier leader's. Empty data removes the holds.
// It runs on the pool, so it never waits behind a lease check, and writes only
// while the lease's token row still holds this lease's token: a former leader's
// late save finds the successor's token and writes nothing. The pool's
// statement_timeout bounds a slow write.
func (s *Store) SaveFederationSyncRetries(ctx context.Context, data []byte) error {
	lease := s.federationLease.held.Load()
	if lease == nil {
		return errors.New("postgres federation runner lease is not held")
	}
	return s.saveFederationSyncRetries(ctx, lease, data)
}

// federationLeaseGuard selects the token row with a share lock, which holds a
// successor's token write until the save commits. A save that waited behind an
// earlier token update checks the row again once that update commits.
const federationLeaseGuard = `SELECT 1 FROM meta WHERE key=$1 AND value=$2 FOR SHARE`

func (s *Store) saveFederationSyncRetries(ctx context.Context, lease *federationLease, data []byte) error {
	var err error
	if len(data) == 0 {
		_, err = s.ExecContext(ctx, `WITH lease AS (`+federationLeaseGuard+`)
			DELETE FROM meta WHERE key=$3 AND EXISTS (SELECT 1 FROM lease)`,
			federationLeaseTokenKey, lease.token, federationSyncRetriesKey)
	} else {
		_, err = s.ExecContext(ctx, `WITH lease AS (`+federationLeaseGuard+`)
			INSERT INTO meta(key,value)
			SELECT $3, ($4::jsonb || pg_catalog.jsonb_build_object('pid', $5::int, 'token', $2::text))::text FROM lease
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			federationLeaseTokenKey, lease.token, federationSyncRetriesKey, string(data), lease.pid)
	}
	if err != nil {
		return fmt.Errorf("write postgres federation sync retries: %w", err)
	}
	return nil
}

// FederationSyncRetries returns the saved holds while the session that wrote
// them still holds the runner lock, and nil otherwise: no row, no runner, a
// different runner, or a value this reader cannot parse. A dead writer's row
// stays in meta until the next leader saves a change. Once the new leader
// writes its token, the old row's token no longer matches, even when the new
// leader's session reuses the old pid. Between the new leader taking the lock
// and writing its token, a reused pid can show the old row; the token write
// can wait behind a former leader's save, so this has no fixed bound.
//
// The daemon that holds the lease reads its holds in memory, so it gets nothing
// here, which keeps a failing save from leaving its own old row on screen.
// On another daemon, a save that keeps failing can leave an old hint until the
// next successful save.
func (s *Store) FederationSyncRetries(ctx context.Context) ([]byte, error) {
	if s.federationLease.held.Load() != nil {
		return nil, nil
	}
	var value, token string
	var pid sql.NullInt64
	err := s.QueryRowContext(ctx, `SELECT m.value, t.value, l.pid
		FROM meta m
		JOIN meta t ON t.key=$3
		LEFT JOIN pg_catalog.pg_locks l ON `+federationRunnerLockMatch+`
		WHERE m.key=$2`, "kata:federation:runner:"+s.schema, federationSyncRetriesKey, federationLeaseTokenKey).Scan(&value, &token, &pid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read postgres federation sync retries: %w", mapSQLError(err, nil))
	}
	// A status request that began before this daemon became leader can finish
	// after it saved and cleared a hold whose empty save failed.
	if s.federationLease.held.Load() != nil || !pid.Valid {
		return nil, nil
	}
	var stamp federationSyncRetryStamp
	if json.Unmarshal([]byte(value), &stamp) != nil || stamp.PID != pid.Int64 || stamp.Token != token {
		return nil, nil
	}
	return []byte(value), nil
}
