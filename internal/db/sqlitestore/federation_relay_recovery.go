package sqlitestore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RelayBindingCursorState reads durable outbox and inbox stream positions and
// endpoint digests for one relay hop at one reset epoch.
func (d *Store) RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayCursorState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayBindingCursorStateTx(ctx, tx, bindingUID, epoch)
}

// RelayOutboxDigestAt returns the envelope digest of one outbox row by sequence.
func (d *Store) RelayOutboxDigestAt(ctx context.Context, bindingUID, stream string, epoch, sequence int64) (string, bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayOutboxDigestAtTx(ctx, tx, bindingUID, stream, epoch, sequence)
}

// RelayRootRollbackState reports whether a spoke holds root-authored history
// rolled back by a restored root hub, without any sibling-relay edits waiting
// for their author relay.
func (d *Store) RelayRootRollbackState(ctx context.Context, q db.RelayRootRollbackQuery) (db.RelayRootRollbackInfo, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayRootRollbackInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()
	pin, err := rootPinTx(ctx, tx, q.ProjectUID, "")
	if err != nil {
		return db.RelayRootRollbackInfo{}, err
	}
	return feddb.RelayRootRollbackStateTx(ctx, tx, q, pin.AuthorityUID)
}

// RecordRelayCheckpointOmissions compares a restored root's re-created recovery
// checkpoint provenance against local live root receipts, persists displaced
// witnesses for any non-local omissions, and reports whether only root-authored
// events were omitted and no local reset blocker is active.
func (d *Store) RecordRelayCheckpointOmissions(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, checkpointReceiptUIDs map[string]struct{}) (bool, error) {
	return retryWrite1(ctx, d, func() (bool, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockProjectAccess(ctx, tx); err != nil {
			return false, err
		}
		ready, err := feddb.RecordRelayCheckpointOmissionsTx(ctx, tx, projectID, projectUID, bindingUID, epoch, d.instanceUID, checkpointReceiptUIDs)
		if err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return ready, nil
	})
}

// RelayCheckpointMetadata returns the installed checkpoint's root manifest
// epoch and snapshot digest and any recorded root-rollback epoch.
func (d *Store) RelayCheckpointMetadata(ctx context.Context, projectUID string) (db.RelayCheckpointMeta, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayCheckpointMeta{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayCheckpointMetadataTx(ctx, tx, projectUID)
}

// RecordRelayPendingReplacementRootEpoch durably records that projectUID still
// requires a fresh replacement checkpoint at or above minRootEpoch.
func (d *Store) RecordRelayPendingReplacementRootEpoch(ctx context.Context, projectUID string, minRootEpoch int64) error {
	return d.relayTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		return feddb.RecordRelayPendingReplacementRootEpochTx(ctx, tx, projectUID, minRootEpoch)
	})
}

// RelayPendingReplacementRootEpoch returns any pending replacement root
// manifest epoch still owed for projectUID.
func (d *Store) RelayPendingReplacementRootEpoch(ctx context.Context, projectUID string) (int64, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayPendingReplacementRootEpochTx(ctx, tx, projectUID)
}

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, _ string, bindingUID string, epoch int64, originUID string) ([]db.RemoteEvent, bool, error) {
	var otherStream bool
	if err := b.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=? AND reset_epoch<=? AND acknowledged=0 AND stream<>?)`,
		bindingUID, epoch, db.RelayStreamEvent,
	).Scan(&otherStream); err != nil {
		return nil, false, err
	}
	if otherStream {
		return nil, true, nil
	}
	rows, err := b.tx.QueryContext(ctx,
		`SELECT source_uid FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch<=? AND acknowledged=0 ORDER BY id ASC`,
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

func (b relayResetBackend) RetireLocalRelayOutbox(ctx context.Context, bindingUID string, throughEpoch int64) error {
	_, err := b.tx.ExecContext(ctx,
		`UPDATE federation_relay_outbox SET emitted=1, acknowledged=1 WHERE binding_uid=? AND reset_epoch<=? AND acknowledged=0`,
		bindingUID, throughEpoch,
	)
	return err
}

func (b relayResetBackend) RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, event db.RemoteEvent) error {
	if err := b.InsertRelayResetEvent(ctx, projectID, event); err != nil {
		return err
	}
	// Restore pending creation attribution for local creations so they stay
	// pending -> verified without regressing through legacy.
	stored, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, event.EventUID))
	if err == nil {
		if err := b.d.retainPendingCreationTx(ctx, b.tx, stored); err != nil {
			return err
		}
	}
	body, err := db.EncodeRelaySourceEvent(event)
	if err != nil {
		return err
	}
	return queueRelayBodyTx(ctx, b.tx, projectID, projectUID, db.RelayStreamEvent, event.EventUID, event.ContentHash, body, b.d.instanceUID)
}
