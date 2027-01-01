package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// ResetFederatedProject clears one replica projection and rewinds its pull boundary.
func (s *Store) ResetFederatedProject(
	ctx context.Context,
	projectID int64,
	replayHorizonEventID int64,
	pullCursorEventID int64,
) error {
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if _, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID)); err != nil {
			return err
		}
		if err := rejectLegacyFederationResetTx(ctx, tx, projectID); err != nil {
			return err
		}
		if err := clearFederatedProjectTx(ctx, tx, projectID, s.InstanceUID()); err != nil {
			return err
		}
		if err := s.restoreRetainedFederationProjection(ctx, tx, projectID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET
replay_horizon_event_id=$1,replay_generation=replay_generation+1,pull_cursor_event_id=$2,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$3`, replayHorizonEventID, pullCursorEventID, projectID)
		return mapSQLError(err, nil)
	})
}

// ResetFederatedProjectIfNoPendingPush retains pending events for issues in
// another project and refuses a reset that would delete other pending events.
func (s *Store) ResetFederatedProjectIfNoPendingPush(
	ctx context.Context,
	projectID int64,
	replayHorizonEventID int64,
	pullCursorEventID int64,
	originInstanceUID string,
	pushCursorEventID int64,
) error {
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if _, err := scanFederationBinding(tx.QueryRowContext(ctx,
			federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID)); err != nil {
			return err
		}
		if err := rejectLegacyFederationResetTx(ctx, tx, projectID); err != nil {
			return err
		}
		var quarantineID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM federation_quarantine
WHERE project_id=$1 AND skipped_at IS NULL ORDER BY id ASC LIMIT 1 FOR UPDATE`, projectID).
			Scan(&quarantineID)
		if err == nil {
			return db.ErrFederationResetBlockedByQuarantine
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return mapSQLError(err, nil)
		}
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e
WHERE e.project_id=$1 AND e.origin_instance_uid=$2 AND e.id>$3 AND `+
			db.FederationResetOwedEventSQL("e", true)+`)`, projectID, originInstanceUID, pushCursorEventID).
			Scan(&pending)
		if err != nil {
			return mapSQLError(err, nil)
		}
		if pending {
			return db.ErrFederationResetBlockedByPendingPush
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_bindings SET
replay_horizon_event_id=$1,replay_generation=replay_generation+1,pull_cursor_event_id=$2,
updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$3`, replayHorizonEventID, pullCursorEventID, projectID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := clearFederatedProjectTx(ctx, tx, projectID, s.InstanceUID()); err != nil {
			return err
		}
		return s.restoreRetainedFederationProjection(ctx, tx, projectID)
	})
}

func (s *Store) restoreRetainedFederationProjection(ctx context.Context, tx *sql.Tx, projectID int64) error {
	kept, err := db.HasKeptFederationEvents(ctx, tx, projectID)
	if err != nil || !kept {
		return err
	}
	return s.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
}

func rejectLegacyFederationResetTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var relayConfig *string
	if err := tx.QueryRowContext(ctx, `SELECT relay_config FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&relayConfig); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		return mapSQLError(err, nil)
	}
	if relayConfig != nil {
		return db.ErrRelayResetRequiresRootProof
	}
	var bindingID int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM external_root_bindings WHERE project_id=$1 LIMIT 1 FOR UPDATE`, projectID).Scan(&bindingID)
	if err == nil {
		return db.ErrFederationResetBlockedByExternalRoot
	}
	if errors.Is(err, sql.ErrNoRows) {
		return feddb.RequireRepresentableWorkflows(ctx, tx, projectID)
	}
	return mapSQLError(err, nil)
}

// clearRelayProjectTx replaces a relay project's projection but keeps
// daemon-local catalog history, such as renames and alias removals, which has
// no root receipt and is not in the snapshot. Every other record, including
// anything a root receipt attests, is replaced.
func clearRelayProjectTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string) error {
	// #nosec G202 -- The event-type list is fixed native SQL; the project values are bound.
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND NOT (type IN (`+db.RelayResetRetainedEventTypesSQL()+`) AND issue_uid IS NULL AND issue_id IS NULL AND NOT EXISTS(SELECT 1 FROM federation_event_provenance p WHERE p.project_uid=$2 AND p.event_uid=events.uid))`, projectID, projectUID); err != nil {
		return mapSQLError(err, nil)
	}
	if err := db.ClearReplacedIssueMoves(ctx, tx, projectID); err != nil {
		return mapSQLError(err, nil)
	}
	if err := db.DetachProjectIssueEvents(ctx, tx, projectID); err != nil {
		return mapSQLError(err, nil)
	}
	return clearFederatedProjectionTx(ctx, tx, projectID)
}

func clearFederatedProjectTx(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string) error {
	if err := reserveFederationResetTx(ctx, tx, projectID); err != nil {
		return err
	}
	if err := db.ClearFederatedMovedIssueHistory(ctx, tx, projectID, originInstanceUID, true); err != nil {
		return err
	}
	if err := db.ClearFederatedProjectEvents(ctx, tx, projectID, originInstanceUID, true); err != nil {
		return mapSQLError(err, nil)
	}
	return clearFederatedProjectionTx(ctx, tx, projectID)
}

func clearFederatedProjectionTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if err := feddb.SaveFederationRecurrences(ctx, tx, projectID); err != nil {
		return err
	}
	if err := feddb.SaveFederationImportMappings(ctx, tx, projectID); err != nil {
		return err
	}
	if err := publications.EnsureNoPending(ctx, tx, projectID, 0); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cron_runs WHERE project_id=$1`, projectID); err != nil {
		return err
	}
	for _, table := range []string{"cron_jobs", "cron_workflows"} {
		//nolint:gosec // Table comes from this fixed list; project ID is bound.
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE project_id=$1", projectID); err != nil {
			return err
		}
	}

	// Delete terminal requests first so the remaining rows protect their issues.
	statements := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM pending_claim_requests WHERE project_id=$1 AND (resolved_at IS NOT NULL OR rejected_at IS NOT NULL)`, []any{projectID}},
		{`DELETE FROM issue_claims WHERE project_id=$1`, []any{projectID}},
		{`DELETE FROM issue_labels WHERE issue_id IN (SELECT id FROM issues WHERE project_id=$1)`, []any{projectID}},
		{`DELETE FROM comments WHERE issue_id IN (SELECT id FROM issues WHERE project_id=$1)`, []any{projectID}},
		{`DELETE FROM links
WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id=$1)
   OR to_issue_id IN (SELECT id FROM issues WHERE project_id=$1)`, []any{projectID}},
		{`DELETE FROM issues WHERE project_id=$1 AND NOT EXISTS (SELECT 1 FROM pending_claim_requests r WHERE r.issue_id=issues.id)`, []any{projectID}},
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return mapSQLError(feddb.PruneClaimRetainedImportMappings(ctx, tx, projectID), nil)
}
