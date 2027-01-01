package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RelayBindingCursorState reads durable outbox and inbox stream positions for
// one relay hop at one reset epoch.
func (s *Store) RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	var state db.RelayCursorState
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		state, txErr = feddb.RelayBindingCursorStateTx(ctx, tx, bindingUID, epoch)
		return mapSQLError(txErr, nil)
	})
	return state, err
}

// RelayRootRollbackState reports whether a spoke holds root-authored events or
// displaced receipts past the restored root hub's current outbox heads, without
// any sibling-relay edits waiting for their author relay.
func (s *Store) RelayRootRollbackState(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch, hubEventHead, hubReceiptHead int64) (db.RelayRootRollbackInfo, error) {
	var info db.RelayRootRollbackInfo
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		pin, err := rootPinTx(ctx, tx, projectUID, "")
		if err != nil {
			return err
		}
		info, err = feddb.RelayRootRollbackStateTx(ctx, tx, projectID, projectUID, bindingUID, pin.AuthorityUID, epoch, hubEventHead, hubReceiptHead)
		return mapSQLError(err, nil)
	})
	return info, err
}

// PendingRelayOutboxSourceUIDs lists unacknowledged outbound event UIDs without
// mutating emitted state.
func (s *Store) PendingRelayOutboxSourceUIDs(ctx context.Context, bindingUID string, epoch int64) ([]string, error) {
	var uids []string
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		uids, txErr = feddb.PendingRelayOutboxSourceUIDsTx(ctx, tx, bindingUID, epoch)
		return mapSQLError(txErr, nil)
	})
	return uids, err
}

// HoldRelayPushQuarantine atomically records a push quarantine for one refused
// subject group and removes only its unaccepted outbox rows so unrelated tasks
// can advance past it.
func (s *Store) HoldRelayPushQuarantine(ctx context.Context, input db.RecordFederationQuarantineParams) (db.FederationQuarantine, error) {
	if err := feddb.ValidateFederationQuarantine(input); err != nil {
		return db.FederationQuarantine{}, err
	}
	if input.Direction != db.FederationQuarantineDirectionPush || input.RelayBindingUID == "" {
		return db.FederationQuarantine{}, db.ErrFederationIngestValidation
	}
	eventUIDs, err := encodeStringList(input.EventUIDs)
	if err != nil {
		return db.FederationQuarantine{}, fmt.Errorf("encode federation quarantine event uids: %w", err)
	}
	var output db.FederationQuarantine
	err = s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		output = db.FederationQuarantine{}
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := s.upstreamRelayGrantTx(ctx, tx, input.RelayBindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || *grant.ProjectID != input.ProjectID || grant.RelayResetEpoch != input.RelayResetEpoch {
			return db.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO federation_quarantine(
  project_id,direction,first_event_id,last_event_id,event_uids,error,created_at
) SELECT $1,$2,$3,$4,$5,$6,$7
WHERE EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=$1)
ON CONFLICT(project_id,direction,first_event_id) WHERE skipped_at IS NULL DO NOTHING`,
			input.ProjectID, string(input.Direction), input.FirstEventID, input.LastEventID, eventUIDs,
			input.Error, formatStoredTime(input.CreatedAt.UTC())); err != nil {
			return mapSQLError(err, nil)
		}
		output, err = scanFederationQuarantine(tx.QueryRowContext(ctx,
			federationQuarantineSelect+` WHERE project_id=$1 AND direction=$2 AND first_event_id=$3 AND skipped_at IS NULL`,
			input.ProjectID, string(input.Direction), input.FirstEventID))
		if errors.Is(err, db.ErrNotFound) {
			output = db.FederationQuarantine{}
			return nil
		}
		if err != nil {
			return err
		}
		for _, uid := range input.EventUIDs {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND acknowledged=0`,
				input.RelayBindingUID, db.RelayStreamEvent, input.RelayResetEpoch, uid,
			); err != nil {
				return mapSQLError(err, nil)
			}
		}
		return nil
	})
	return output, err
}

func (s *Store) requeueRelayQuarantineEventsTx(ctx context.Context, tx *sql.Tx, projectID int64, eventUIDs []string) error {
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, projectID))
	if err != nil {
		return err
	}
	if binding.Role != db.FederationRoleSpoke || binding.RelayConfig == nil {
		return nil
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return mapSQLError(err, nil)
	}
	c := binding.RelayConfig
	for _, evUID := range eventUIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4)`,
			c.BindingUID, db.RelayStreamEvent, c.ResetEpoch, evUID,
		).Scan(&exists); err != nil {
			return mapSQLError(err, nil)
		}
		if exists {
			continue
		}
		ev, err := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, evUID))
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		source := db.RemoteEventFromStored(ev)
		body, err := db.EncodeRelaySourceEvent(source)
		if err != nil {
			return err
		}
		if err := queueRelayBodyTx(ctx, tx, projectID, projectUID, db.RelayStreamEvent, source.EventUID, source.ContentHash, body, s.instanceUID); err != nil {
			return err
		}
	}
	return nil
}

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, _ string, bindingUID string, epoch int64, originUID string) ([]db.RemoteEvent, bool, error) {
	var otherStream bool
	if err := b.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND reset_epoch=$2 AND acknowledged=0 AND stream<>$3)`,
		bindingUID, epoch, db.RelayStreamEvent,
	).Scan(&otherStream); err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	if otherStream {
		return nil, true, nil
	}
	rows, err := b.tx.QueryContext(ctx,
		`SELECT source_uid FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 ORDER BY id ASC`,
		bindingUID, db.RelayStreamEvent, epoch,
	)
	if err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	var uids []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, err
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	localEvents := make([]db.RemoteEvent, 0, len(uids))
	for _, evUID := range uids {
		ev, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, evUID))
		if err != nil {
			return nil, true, nil
		}
		if ev.OriginInstanceUID != originUID {
			return nil, true, nil
		}
		localEvents = append(localEvents, db.RemoteEventFromStored(ev))
	}
	return localEvents, false, nil
}

func (b relayResetBackend) RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, event db.RemoteEvent) error {
	if err := b.InsertRelayResetEvent(ctx, projectID, event); err != nil {
		return err
	}
	body, err := db.EncodeRelaySourceEvent(event)
	if err != nil {
		return err
	}
	return queueRelayBodyTx(ctx, b.tx, projectID, projectUID, db.RelayStreamEvent, event.EventUID, event.ContentHash, body, b.d.instanceUID)
}
