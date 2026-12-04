package db

import (
	"context"
	"database/sql"
)

type claimCleanupDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ClaimCleanupRequests lists rejected claims whose issues need rebuilding.
func ClaimCleanupRequests(ctx context.Context, q claimCleanupDB, projectID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT request_uid FROM pending_claim_requests WHERE project_id=$1 AND rejected_at IS NOT NULL AND last_error IN ('set aside at upgrade', 'set aside: waited past limit')`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var requests []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		requests = append(requests, uid)
	}
	return requests, rows.Err()
}

// FinishClaimCleanup acknowledges the requests included in a rebuild.
func FinishClaimCleanup(ctx context.Context, q claimCleanupDB, requests []string) error {
	for _, uid := range requests {
		_, err := q.ExecContext(ctx, `UPDATE pending_claim_requests SET last_error=CASE last_error WHEN 'set aside at upgrade' THEN 'set aside during upgrade' ELSE 'set aside: waited too long' END WHERE request_uid=$1 AND rejected_at IS NOT NULL AND last_error IN ('set aside at upgrade', 'set aside: waited past limit')`, uid)
		if err != nil {
			return err
		}
	}
	return nil
}
