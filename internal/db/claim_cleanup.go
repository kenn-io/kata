package db

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
)

const claimCleanupPrefix = "claim_cleanup."
const claimCleanupResetPrefix = "claim_cleanup_reset."

type claimCleanupDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

type claimCleanupRequestsKey struct{}

func WithClaimCleanupRequests(ctx context.Context, requests []string) context.Context {
	return context.WithValue(ctx, claimCleanupRequestsKey{}, requests)
}

// ClaimCleanupRequests retains cleanup independently of the issue and request
// rows, which a rebuild can delete before its resets are published.
func ClaimCleanupRequests(ctx context.Context, q claimCleanupDB, projectID int64) ([]string, error) {
	var projectUID string
	if err := q.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return nil, err
	}
	prefix := claimCleanupPrefix + projectUID + "."
	_, err := q.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1||request_uid,'1' FROM pending_claim_requests WHERE project_id=$2 AND rejected_at IS NOT NULL AND last_error IN ('set aside at upgrade', 'set aside: waited past limit') ON CONFLICT(key) DO NOTHING`, prefix, projectID)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT key FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		requests = append(requests, key)
	}
	return requests, rows.Err()
}

// RecordClaimCleanupResets stores the exact resets in the rebuild transaction.
func RecordClaimCleanupResets(ctx context.Context, tx *sql.Tx, resets []FederationProjectReset) error {
	requests, _ := ctx.Value(claimCleanupRequestsKey{}).([]string)
	for _, key := range requests {
		prefix := claimCleanupResetPrefix + strings.TrimPrefix(key, claimCleanupPrefix) + "."
		for _, reset := range resets {
			var projectUID string
			if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, reset.ProjectID).Scan(&projectUID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1,$2 WHERE EXISTS (SELECT 1 FROM meta WHERE key=$3) ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE CAST(meta.value AS BIGINT)<CAST(excluded.value AS BIGINT)`, prefix+projectUID, strconv.FormatInt(reset.EventID, 10), key)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ClaimCleanupResets recovers committed resets after an interrupted rebuild.
func ClaimCleanupResets(ctx context.Context, q claimCleanupDB, requests []string) ([]FederationProjectReset, error) {
	byProject := map[int64]int64{}
	for _, key := range requests {
		prefix := claimCleanupResetPrefix + strings.TrimPrefix(key, claimCleanupPrefix) + "."
		rows, err := q.QueryContext(ctx, `SELECT p.id,m.value FROM meta m JOIN projects p ON m.key=$1||p.uid`, prefix)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var projectID int64
			var value string
			if err := rows.Scan(&projectID, &value); err != nil {
				rows.Close()
				return nil, err
			}
			cursor, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				rows.Close()
				return nil, err
			}
			byProject[projectID] = max(byProject[projectID], cursor)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	var resets []FederationProjectReset
	for projectID, cursor := range byProject {
		resets = append(resets, FederationProjectReset{ProjectID: projectID, EventID: cursor})
	}
	return resets, nil
}

// FinishClaimCleanup acknowledges work and its resets together.
func FinishClaimCleanup(ctx context.Context, q claimCleanupDB, requests []string) error {
	tx, err := q.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range requests {
		uid := key[strings.LastIndexByte(key, '.')+1:]
		_, err := tx.ExecContext(ctx, `UPDATE pending_claim_requests SET last_error=CASE last_error WHEN 'set aside at upgrade' THEN 'set aside during upgrade' ELSE 'set aside: waited too long' END WHERE request_uid=$1 AND rejected_at IS NOT NULL AND last_error IN ('set aside at upgrade', 'set aside: waited past limit')`, uid)
		if err != nil {
			return err
		}
		prefix := claimCleanupResetPrefix + strings.TrimPrefix(key, claimCleanupPrefix) + "."
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1 OR substr(key,1,length($2))=$2`, key, prefix); err != nil {
			return err
		}
	}
	return tx.Commit()
}
