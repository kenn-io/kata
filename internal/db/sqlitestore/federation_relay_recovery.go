package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RelayBindingCursorState reads durable outbox and inbox stream positions for
// one relay hop at one reset epoch.
func (d *Store) RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayCursorState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayBindingCursorStateTx(ctx, tx, bindingUID, epoch)
}

// RelayRootRollbackState reports whether a spoke holds root-authored events or
// displaced receipts past the restored root hub's current outbox heads, without
// any sibling-relay edits waiting for their author relay.
func (d *Store) RelayRootRollbackState(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch, hubEventHead, hubReceiptHead int64) (db.RelayRootRollbackInfo, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayRootRollbackInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()
	pin, err := rootPinTx(ctx, tx, projectUID, "")
	if err != nil {
		return db.RelayRootRollbackInfo{}, err
	}
	return feddb.RelayRootRollbackStateTx(ctx, tx, projectID, projectUID, bindingUID, pin.AuthorityUID, epoch, hubEventHead, hubReceiptHead)
}

// PendingRelayOutboxSourceUIDs lists unacknowledged outbound event UIDs without
// mutating emitted state.
func (d *Store) PendingRelayOutboxSourceUIDs(ctx context.Context, bindingUID string, epoch int64) ([]string, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.PendingRelayOutboxSourceUIDsTx(ctx, tx, bindingUID, epoch)
}

// HoldRelayPushQuarantine atomically records a push quarantine for one refused
// subject group and removes only its unaccepted outbox rows so unrelated tasks
// can advance past it.
func (d *Store) HoldRelayPushQuarantine(ctx context.Context, p db.RecordFederationQuarantineParams) (db.FederationQuarantine, error) {
	return retryWrite1(ctx, d, func() (db.FederationQuarantine, error) {
		if err := validateFederationQuarantine(p); err != nil {
			return db.FederationQuarantine{}, err
		}
		if p.Direction != db.FederationQuarantineDirectionPush || p.RelayBindingUID == "" {
			return db.FederationQuarantine{}, db.ErrFederationIngestValidation
		}
		eventUIDs, err := json.Marshal(p.EventUIDs)
		if err != nil {
			return db.FederationQuarantine{}, fmt.Errorf("encode federation quarantine event uids: %w", err)
		}
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.FederationQuarantine{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockProjectAccess(ctx, tx); err != nil {
			return db.FederationQuarantine{}, err
		}
		grant, err := d.upstreamRelayGrantTx(ctx, tx, p.RelayBindingUID)
		if err != nil {
			return db.FederationQuarantine{}, err
		}
		if grant.ProjectID == nil || *grant.ProjectID != p.ProjectID || grant.RelayResetEpoch != p.RelayResetEpoch {
			return db.FederationQuarantine{}, db.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO federation_quarantine(
				project_id, direction, first_event_id, last_event_id, event_uids, error, created_at
			)
			SELECT ?, ?, ?, ?, ?, ?, ?
			WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)
			ON CONFLICT(project_id, direction, first_event_id) WHERE skipped_at IS NULL DO NOTHING`,
			p.ProjectID, string(p.Direction), p.FirstEventID, p.LastEventID, string(eventUIDs),
			p.Error, p.CreatedAt.UTC().Format(sqliteTimeFormat), p.ProjectID); err != nil {
			return db.FederationQuarantine{}, fmt.Errorf("hold relay push quarantine: %w", err)
		}
		q, err := scanFederationQuarantine(tx.QueryRowContext(ctx,
			federationQuarantineSelect+` WHERE project_id = ? AND direction = ? AND first_event_id = ? AND skipped_at IS NULL`,
			p.ProjectID, string(p.Direction), p.FirstEventID))
		if errors.Is(err, db.ErrNotFound) {
			return db.FederationQuarantine{}, nil
		}
		if err != nil {
			return db.FederationQuarantine{}, err
		}
		for _, uid := range p.EventUIDs {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=? AND acknowledged=0`,
				p.RelayBindingUID, db.RelayStreamEvent, p.RelayResetEpoch, uid,
			); err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("remove held relay outbox event %s: %w", uid, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return db.FederationQuarantine{}, err
		}
		return q, nil
	})
}

func (d *Store) requeueRelayQuarantineEventsTx(ctx context.Context, tx *sql.Tx, projectID int64, eventUIDs []string) error {
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if err != nil {
		return err
	}
	if binding.Role != db.FederationRoleSpoke || binding.RelayConfig == nil {
		return nil
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	c := binding.RelayConfig
	for _, evUID := range eventUIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=?)`,
			c.BindingUID, db.RelayStreamEvent, c.ResetEpoch, evUID,
		).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		ev, err := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, evUID))
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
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
		if err := queueRelayBodyTx(ctx, tx, projectID, projectUID, db.RelayStreamEvent, source.EventUID, source.ContentHash, body, d.instanceUID); err != nil {
			return err
		}
	}
	return nil
}

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, _ string, bindingUID string, epoch int64, originUID string) ([]db.RemoteEvent, bool, error) {
	var otherStream bool
	if err := b.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=? AND reset_epoch=? AND acknowledged=0 AND stream<>?)`,
		bindingUID, epoch, db.RelayStreamEvent,
	).Scan(&otherStream); err != nil {
		return nil, false, err
	}
	if otherStream {
		return nil, true, nil
	}
	rows, err := b.tx.QueryContext(ctx,
		`SELECT source_uid FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND acknowledged=0 ORDER BY id ASC`,
		bindingUID, db.RelayStreamEvent, epoch,
	)
	if err != nil {
		return nil, false, err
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
		ev, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, evUID))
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
