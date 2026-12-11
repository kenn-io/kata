package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/kata/internal/api"
)

const federationSyncRetriesKey = "federation_sync_retries."

func (s *Store) SaveFederationSyncRetries(ctx context.Context, data []byte) error {
	pid := s.federationLease.pid.Load()
	if pid == 0 {
		return errors.New("postgres federation runner lease is not held")
	}
	return s.saveFederationSyncRetries(ctx, pid, data)
}

func (s *Store) saveFederationSyncRetries(ctx context.Context, pid int64, data []byte) error {
	key := federationSyncRetriesKey + strconv.FormatInt(pid, 10)
	var err error
	if len(data) == 0 {
		_, err = s.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, key)
	} else {
		_, err = s.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, string(data))
	}
	if err != nil {
		return fmt.Errorf("write postgres federation sync retries: %w", err)
	}
	return nil
}

func (s *Store) FederationSyncRetries(ctx context.Context) (map[int64]api.FederationSyncRetry, error) {
	if s.federationLease.pid.Load() != 0 {
		return nil, nil
	}
	var value string
	err := s.QueryRowContext(ctx, `SELECT m.value FROM meta m JOIN pg_catalog.pg_locks l ON `+federationRunnerLockMatch+` AND m.key = $2 || l.pid::text`, "kata:federation:runner-ready:"+s.schema, federationSyncRetriesKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read postgres federation sync retries: %w", mapSQLError(err, nil))
	}
	var holds map[int64]api.FederationSyncRetry
	if s.federationLease.pid.Load() != 0 || json.Unmarshal([]byte(value), &holds) != nil {
		return nil, nil
	}
	return holds, nil
}
