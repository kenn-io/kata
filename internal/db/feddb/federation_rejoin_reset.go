package feddb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// ResetProjectForRejoinTx clears a project's local federated state in one
// transaction while keeping the project row and its aliases intact.
func ResetProjectForRejoinTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string, clearProjection func(context.Context, *sql.Tx, int64) error, retireUIDState func(context.Context, *sql.Tx, string) error) error {
	var hasDownstream bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_enrollments WHERE project_id=$1 AND revoked_at IS NULL)`, projectID).Scan(&hasDownstream); err != nil {
		return fmt.Errorf("check active downstream enrollments: %w", err)
	}
	if hasDownstream {
		return db.ErrFederationResetBlockedByDownstream
	}
	if err := db.ClearReplacedIssueMoves(ctx, tx, projectID); err != nil {
		return err
	}
	if err := db.DetachProjectIssueEvents(ctx, tx, projectID); err != nil {
		return err
	}
	//nolint:gosec // Fixed constants and event-type SQL only; values use placeholders.
	for _, stmt := range []string{
		`DELETE FROM meta WHERE key IN (SELECT '` + db.PrivateIssuePrefix + `' || uid FROM issues WHERE project_id=$1)`,
		`DELETE FROM pending_claim_requests WHERE project_id=$1`,
		`DELETE FROM events WHERE project_id=$1 AND NOT (type IN (` + db.RelayResetRetainedEventTypesSQL() + `) AND issue_uid IS NULL AND issue_id IS NULL)`,
		`DELETE FROM federation_quarantine WHERE project_id=$1`,
		`DELETE FROM federation_sync_status WHERE project_id=$1`,
		`DELETE FROM federation_bindings WHERE project_id=$1`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, projectID); err != nil {
			return fmt.Errorf("clear project data for rejoin: %w", err)
		}
	}
	if err := clearProjection(ctx, tx, projectID); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM federation_entity_provenance WHERE project_uid=$1`,
		`DELETE FROM federation_event_provenance WHERE project_uid=$1`,
		`DELETE FROM federation_embedding_artifacts WHERE project_uid=$1`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, projectUID); err != nil {
			return fmt.Errorf("clear federation rejoin state: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key IN ($1,$2)`, db.FederationLeaveFencePrefix+projectUID, db.FederationHeldCursorPrefix+projectUID); err != nil {
		return fmt.Errorf("clear federation rejoin meta: %w", err)
	}
	if err := ClearFederationImportMappings(ctx, tx, projectID); err != nil {
		return err
	}
	if err := ClearFederationProjectIdentityDependencies(ctx, tx, projectUID); err != nil {
		return err
	}
	return retireUIDState(ctx, tx, projectUID)
}
