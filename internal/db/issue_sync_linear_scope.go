package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RejectOverlappingLinearScopes prevents team and project imports from
// creating independent mappings for the same remote issue. The caller must
// hold the project binding lock for the duration of its transaction.
func RejectOverlappingLinearScopes(ctx context.Context, tx *sql.Tx, p UpsertIssueSyncBindingParams) error {
	if p.Provider != "linear" {
		return nil
	}
	parts := strings.Split(p.RemoteID, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT remote_id FROM issue_sync_bindings WHERE project_id=$1 AND provider=$2`, p.ProjectID, p.Provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var remote string
		if err := rows.Scan(&remote); err != nil {
			return err
		}
		other := strings.Split(remote, "/")
		if (len(other) == 2 || len(other) == 3) && len(other) != len(parts) && other[0] == parts[0] && other[1] == parts[1] {
			return fmt.Errorf("%w: Linear team and project scopes overlap; choose one scope for this team", ErrImportValidation)
		}
	}
	return rows.Err()
}
