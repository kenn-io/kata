package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// ValidateRelayLifecycle checks retained federation work before lifecycle changes.
func (d *Store) ValidateRelayLifecycle(ctx context.Context, projectID int64) error {
	return d.relayTx(ctx, func(tx *sql.Tx) error { return d.validateRelayLifecycleTx(ctx, tx, projectID, false) })
}

// ValidateFederationLeave checks retained work before detaching a replica.
func (d *Store) ValidateFederationLeave(ctx context.Context, projectID int64) error {
	return d.relayTx(ctx, func(tx *sql.Tx) error { return d.validateRelayLifecycleTx(ctx, tx, projectID, true) })
}

// FenceFederationLeave fences a replica before its credentials are revoked.
func (d *Store) FenceFederationLeave(ctx context.Context, projectID int64) error {
	return d.fenceRelayDisconnect(ctx, projectID, true, false)
}

// FenceEndedFederationLeave fences a replica whose provider confirmed access ended.
func (d *Store) FenceEndedFederationLeave(ctx context.Context, projectID int64) error {
	return d.fenceRelayDisconnect(ctx, projectID, true, true)
}

// FenceRelayDisconnect validates retained relay work and disables writes in
// one transaction so a concurrent local mutation cannot slip between the two.
func (d *Store) FenceRelayDisconnect(ctx context.Context, projectID int64) error {
	return d.fenceRelayDisconnect(ctx, projectID, false, false)
}

func (d *Store) fenceRelayDisconnect(ctx context.Context, projectID int64, leaving, ended bool) error {
	// Match the local move lock order before applying a caller's policy fence;
	// the pending-move check and durable write pause must be indivisible.
	original := ctx
	ctx = db.WithTransactionFence(ctx, func(fenceCtx context.Context, tx db.Transaction) error {
		if err := lockProjectAccessExclusive(fenceCtx, tx); err != nil {
			return err
		}
		return db.ApplyTransactionFence(original, tx)
	})
	return d.relayTx(ctx, func(tx *sql.Tx) error {
		if !ended {
			if err := db.CheckFederationMoveSourceLifecycle(ctx, tx, projectID, d.InstanceUID(), leaving); err != nil {
				return err
			}
		}
		if leaving {
			fenced, err := db.FederationLeaveFenceExists(ctx, tx, projectID)
			if err != nil {
				return err
			}
			if fenced {
				return d.relayReset(tx).ValidateLifecycle(ctx, projectID)
			}
			if err := db.PrepareFederationLeaveFence(ctx, tx, projectID, d.InstanceUID()); err != nil {
				return err
			}
		}
		return d.relayReset(tx).FenceDisconnect(ctx, projectID, leaving)
	})
}

func (d *Store) validateRelayLifecycleTx(ctx context.Context, tx *sql.Tx, projectID int64, leaving bool) error {
	if err := db.CheckFederationMoveSourceLifecycle(ctx, tx, projectID, d.InstanceUID(), leaving); err != nil {
		return err
	}
	return d.relayReset(tx).ValidateLifecycle(ctx, projectID)
}

func (d *Store) discardRelayHopStateTx(ctx context.Context, tx *sql.Tx, projectID int64, relay *db.RelayBindingConfig) error {
	return d.relayReset(tx).DiscardHopState(ctx, projectID, relay)
}

// deleteRelayBindingStateTx removes one relay binding's outbox, inbox and
// cursor rows. Revocation and detach call it in the transaction that ends the
// binding's authority; live bindings keep their rows.
func deleteRelayBindingStateTx(ctx context.Context, tx *sql.Tx, bindingUID string) error {
	for _, query := range []string{
		`DELETE FROM federation_relay_outbox WHERE binding_uid=$1`,
		`DELETE FROM federation_relay_inbox WHERE binding_uid=$1`,
		`DELETE FROM federation_relay_cursors WHERE binding_uid=$1`,
	} {
		if _, err := tx.ExecContext(ctx, query, bindingUID); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return mapSQLError(feddb.DeleteRelayPushHoldsByBindingTx(ctx, tx, bindingUID), nil)
}

func (b relayResetBackend) DeleteRelayBindingState(ctx context.Context, bindingUID string) error {
	return deleteRelayBindingStateTx(ctx, b.tx, bindingUID)
}

func (b relayResetBackend) ProjectUID(ctx context.Context, projectID int64) (string, error) {
	var projectUID string
	err := b.tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID)
	return projectUID, err
}

func (b relayResetBackend) RelayBinding(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	return scanFederationBinding(b.tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
}

func (b relayResetBackend) RelayUpstreamDeliveriesOwed(ctx context.Context, projectUID, bindingUID string, ignoreHeld bool) (bool, error) {
	if !ignoreHeld {
		var owed bool
		err := b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox o
WHERE o.project_uid=$1 AND o.binding_uid=$2 AND o.acknowledged=0)`, projectUID, bindingUID).Scan(&owed)
		if err != nil || owed {
			return owed, mapSQLError(err, nil)
		}
		holds, err := feddb.ActiveRelayPushHoldsTx(ctx, b.tx, bindingUID)
		return len(holds) > 0, mapSQLError(err, nil)
	}
	heldUIDs, err := feddb.HeldRelaySourceUIDsTx(ctx, b.tx, bindingUID)
	if err != nil {
		return false, mapSQLError(err, nil)
	}
	if len(heldUIDs) == 0 {
		var owed bool
		err := b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox o
WHERE o.project_uid=$1 AND o.binding_uid=$2 AND o.acknowledged=0)`, projectUID, bindingUID).Scan(&owed)
		return owed, mapSQLError(err, nil)
	}
	rows, err := b.tx.QueryContext(ctx, `SELECT o.stream, o.source_uid FROM federation_relay_outbox o
WHERE o.project_uid=$1 AND o.binding_uid=$2 AND o.acknowledged=0`, projectUID, bindingUID)
	if err != nil {
		return false, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var stream, sourceUID string
		if err := rows.Scan(&stream, &sourceUID); err != nil {
			return false, mapSQLError(err, nil)
		}
		if stream != db.RelayStreamEvent || !heldUIDs[sourceUID] {
			return true, nil
		}
	}
	return false, mapSQLError(rows.Err(), nil)
}

func (b relayResetBackend) RelayLocalEventsAwaitingReceipt(ctx context.Context, projectUID, bindingUID string, epoch int64, originUID string, ignoreHeld bool) ([]feddb.RelayEventRef, error) {
	var heldUIDs map[string]bool
	if ignoreHeld {
		var err error
		heldUIDs, err = feddb.HeldRelaySourceUIDsTx(ctx, b.tx, bindingUID)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
	}
	rows, err := b.tx.QueryContext(ctx, `SELECT o.source_uid,o.source_hash FROM federation_relay_outbox o
WHERE o.project_uid=$1 AND o.binding_uid=$2 AND o.reset_epoch=$3 AND o.stream='events'
  AND o.envelope::jsonb->'path'->>0=$4
  AND NOT EXISTS(SELECT 1 FROM federation_event_provenance r WHERE r.project_uid=o.project_uid AND r.event_uid=o.source_uid AND r.content_hash=o.source_hash)
ORDER BY o.id`, projectUID, bindingUID, epoch, originUID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var refs []feddb.RelayEventRef
	for rows.Next() {
		var ref feddb.RelayEventRef
		if err := rows.Scan(&ref.EventUID, &ref.ContentHash); err != nil {
			return nil, mapSQLError(err, nil)
		}
		if heldUIDs[ref.EventUID] {
			continue
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return refs, mapSQLError(rows.Close(), nil)
}

func (b relayResetBackend) PendingClaimRequestsOpen(ctx context.Context, projectID int64) (bool, error) {
	var open bool
	err := b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pending_claim_requests
WHERE project_id=$1 AND rejected_at IS NULL AND resolved_at IS NULL)`, projectID).Scan(&open)
	return open, err
}

func (b relayResetBackend) RelayDownstreamDeliveriesOwed(ctx context.Context, projectUID string) (bool, error) {
	var owed bool
	err := b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_relay_outbox o
JOIN federation_enrollments e ON e.relay_binding_uid=o.binding_uid AND e.relay_reset_epoch=o.reset_epoch
WHERE o.project_uid=$1 AND o.acknowledged=0 AND e.revoked_at IS NULL)`, projectUID).Scan(&owed)
	return owed, err
}

func (b relayResetBackend) RelayDownstreamEnrollmentsActive(ctx context.Context, projectID int64) (bool, error) {
	var active bool
	err := b.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_enrollments WHERE project_id=$1 AND relay_protocol_version=1 AND revoked_at IS NULL)`, projectID).Scan(&active)
	if err != nil {
		return false, mapSQLError(err, nil)
	}
	return active, nil
}

func (b relayResetBackend) LockProject(ctx context.Context, projectID int64) error {
	_, err := scanProject(b.tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1 FOR UPDATE`, projectID))
	return err
}

func (b relayResetBackend) RejectIssueSyncedProject(ctx context.Context, projectID int64) error {
	return rejectIssueSyncedFederationProject(ctx, b.tx, projectID)
}

func (b relayResetBackend) RejectExternalRootProject(ctx context.Context, projectID int64) error {
	var bindingID int64
	err := b.tx.QueryRowContext(ctx, `SELECT id FROM external_root_bindings
WHERE project_id=$1 AND active=1 LIMIT 1`, projectID).Scan(&bindingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return mapSQLError(err, nil)
	}
	return db.ErrExternalRootFederationConflict
}

func (b relayResetBackend) DisableRelayPush(ctx context.Context, projectID int64, enabled bool) error {
	_, err := b.tx.ExecContext(ctx, `UPDATE federation_bindings
SET enabled=$3,push_enabled=0,
    updated_at=to_char(now() AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
WHERE project_id=$1 AND role=$2 AND (enabled<>$3 OR push_enabled<>0)`, projectID, string(db.FederationRoleSpoke), storedBool(enabled))
	if err != nil {
		return mapSQLError(err, nil)
	}
	return nil
}

func (b relayResetBackend) ReconcileBindingTransitionLinks(ctx context.Context, previous *db.FederationBinding, next db.FederationBinding) error {
	return reconcileFederationBindingTransitionLinks(ctx, b.tx, previous, next)
}
