package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// RelayBindingCursorState reads durable outbox and inbox stream positions and
// endpoint digests for one relay hop at one reset epoch.
func (s *Store) RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	var state db.RelayCursorState
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		state, txErr = feddb.RelayBindingCursorStateTx(ctx, tx, bindingUID, epoch)
		return mapSQLError(txErr, nil)
	})
	return state, err
}

// RelayOutboxDigestAt returns the envelope digest of one outbox row by sequence.
func (s *Store) RelayOutboxDigestAt(ctx context.Context, bindingUID, stream string, epoch, sequence int64) (string, bool, error) {
	var digest string
	var found bool
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		digest, found, txErr = feddb.RelayOutboxDigestAtTx(ctx, tx, bindingUID, stream, epoch, sequence)
		return mapSQLError(txErr, nil)
	})
	return digest, found, err
}

// RelayRootRollbackState reports whether a spoke holds root-authored history
// rolled back by a restored root hub, without any sibling-relay edits waiting
// for their author relay.
func (s *Store) RelayRootRollbackState(ctx context.Context, q db.RelayRootRollbackQuery) (db.RelayRootRollbackInfo, error) {
	var info db.RelayRootRollbackInfo
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		pin, err := rootPinTx(ctx, tx, q.ProjectUID, "")
		if err != nil {
			return err
		}
		info, err = feddb.RelayRootRollbackStateTx(ctx, tx, q, pin.AuthorityUID)
		return mapSQLError(err, nil)
	})
	return info, err
}

// RecordRelayCheckpointOmissions compares a restored root's re-created recovery
// checkpoint provenance against local live root receipts, persists displaced
// witnesses for any non-local omissions, and reports whether only root-authored
// events were omitted and no local reset blocker is active.
func (s *Store) RecordRelayCheckpointOmissions(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, checkpointReceiptUIDs map[string]struct{}) (bool, error) {
	var ready bool
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		var txErr error
		ready, txErr = feddb.RecordRelayCheckpointOmissionsTx(ctx, tx, projectID, projectUID, bindingUID, epoch, s.instanceUID, checkpointReceiptUIDs)
		return mapSQLError(txErr, nil)
	})
	return ready, err
}

// RelayCheckpointMetadata returns the installed checkpoint's root manifest
// epoch and snapshot digest and any recorded root-rollback epoch.
func (s *Store) RelayCheckpointMetadata(ctx context.Context, projectUID string) (db.RelayCheckpointMeta, error) {
	var meta db.RelayCheckpointMeta
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		meta, txErr = feddb.RelayCheckpointMetadataTx(ctx, tx, projectUID)
		return mapSQLError(txErr, nil)
	})
	return meta, err
}

// RecordRelayPendingReplacementRootEpoch durably records that projectUID still
// requires a fresh replacement checkpoint at or above minRootEpoch.
func (s *Store) RecordRelayPendingReplacementRootEpoch(ctx context.Context, projectUID string, minRootEpoch int64) error {
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		return mapSQLError(feddb.RecordRelayPendingReplacementRootEpochTx(ctx, tx, projectUID, minRootEpoch), nil)
	})
}

// RelayPendingReplacementRootEpoch returns any pending replacement root
// manifest epoch still owed for projectUID.
func (s *Store) RelayPendingReplacementRootEpoch(ctx context.Context, projectUID string) (int64, error) {
	var pending int64
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		pending, txErr = feddb.RelayPendingReplacementRootEpochTx(ctx, tx, projectUID)
		return mapSQLError(txErr, nil)
	})
	return pending, err
}

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, _ string, bindingUID string, epoch int64, originUID string, allowForwarded bool) ([]feddb.RelayPreservedEvent, bool, error) {
	var otherStream bool
	if err := b.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND reset_epoch<=$2 AND acknowledged=0 AND stream<>$3)`,
		bindingUID, epoch, db.RelayStreamEvent,
	).Scan(&otherStream); err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	if otherStream {
		return nil, true, nil
	}
	rows, err := b.tx.QueryContext(ctx,
		`SELECT source_uid, envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch<=$3 AND acknowledged=0 ORDER BY id ASC`,
		bindingUID, db.RelayStreamEvent, epoch,
	)
	if err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	type pendingRow struct {
		uid      string
		envelope string
	}
	var pending []pendingRow
	for rows.Next() {
		var row pendingRow
		if err := rows.Scan(&row.uid, &row.envelope); err != nil {
			_ = rows.Close()
			return nil, false, mapSQLError(err, nil)
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, false, mapSQLError(err, nil)
	}
	localEvents := make([]feddb.RelayPreservedEvent, 0, len(pending))
	for _, row := range pending {
		var env db.RelayEnvelope
		if err := json.Unmarshal([]byte(row.envelope), &env); err != nil || len(env.Path) == 0 {
			return nil, true, nil
		}
		ev, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, row.uid))
		if err != nil {
			return nil, true, nil
		}
		if env.SourceUID != ev.UID || env.SourceHash != ev.ContentHash {
			return nil, true, nil
		}
		if !allowForwarded && ev.OriginInstanceUID != originUID {
			return nil, true, nil
		}
		localEvents = append(localEvents, feddb.RelayPreservedEvent{
			Event: db.RemoteEventFromStored(ev),
			Path:  env.Path,
		})
	}
	return localEvents, false, nil
}

func (b relayResetBackend) RetireLocalRelayOutbox(ctx context.Context, bindingUID string, throughEpoch int64) error {
	_, err := b.tx.ExecContext(ctx,
		`UPDATE federation_relay_outbox SET emitted=1, acknowledged=1 WHERE binding_uid=$1 AND reset_epoch<=$2 AND acknowledged=0`,
		bindingUID, throughEpoch,
	)
	return mapSQLError(err, nil)
}

func (b relayResetBackend) RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, preserved feddb.RelayPreservedEvent, upstreamGrant db.FederationEnrollment) error {
	event := preserved.Event
	if err := b.InsertRelayResetEvent(ctx, projectID, event); err != nil {
		return err
	}
	if event.OriginInstanceUID == b.d.instanceUID {
		stored, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, event.EventUID))
		if err == nil {
			if err := b.d.retainPendingCreationTx(ctx, b.tx, stored); err != nil {
				return mapSQLError(err, nil)
			}
		}
	}
	body, err := db.EncodeRelaySourceEvent(event)
	if err != nil {
		return err
	}
	return mapSQLError(queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, preserved.Path), b.tx, projectID, projectUID, db.RelayStreamEvent, event.EventUID, event.ContentHash, body, b.d.instanceUID, upstreamGrant), nil)
}
