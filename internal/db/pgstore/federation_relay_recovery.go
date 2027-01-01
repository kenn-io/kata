package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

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

// RelayCheckpointMetadata returns the installed checkpoint's root manifest epoch
// and any recorded root-rollback epoch.
func (s *Store) RelayCheckpointMetadata(ctx context.Context, projectUID string) (int64, int64, error) {
	var installed, rollback int64
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		installed, rollback, txErr = feddb.RelayCheckpointMetadataTx(ctx, tx, projectUID)
		return mapSQLError(txErr, nil)
	})
	return installed, rollback, err
}

// HeldRelayPushEvents decodes durable held-outbox source events for eventUIDs.
func (s *Store) HeldRelayPushEvents(ctx context.Context, projectUID string, eventUIDs []string) ([]db.RemoteEvent, bool, error) {
	var events []db.RemoteEvent
	var ok bool
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		events, ok, txErr = feddb.HeldRelayPushEventsTx(ctx, tx, projectUID, eventUIDs)
		return mapSQLError(txErr, nil)
	})
	return events, ok, err
}

// CountPendingRelayOutboxEvents counts unacknowledged outbound event rows for
// (bindingUID, epoch) without mutating emitted state.
func (s *Store) CountPendingRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (int, error) {
	var count int
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		count, txErr = feddb.CountPendingRelayOutboxEventsTx(ctx, tx, bindingUID, epoch)
		return mapSQLError(txErr, nil)
	})
	return count, err
}

// HoldRelayPushQuarantine atomically records or merges a push quarantine,
// persists each event's immutable outbox envelope in durable hold metadata, and
// removes those unaccepted rows from the active outbox so unrelated tasks can advance.
func (s *Store) HoldRelayPushQuarantine(ctx context.Context, input db.RecordFederationQuarantineParams, mergeQuarantineID int64) (db.FederationQuarantine, error) {
	if err := feddb.ValidateFederationQuarantine(input); err != nil {
		return db.FederationQuarantine{}, err
	}
	if input.Direction != db.FederationQuarantineDirectionPush || input.RelayBindingUID == "" {
		return db.FederationQuarantine{}, db.ErrFederationIngestValidation
	}
	var out db.FederationQuarantine
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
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
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, input.ProjectID).Scan(&projectUID); err != nil {
			return mapSQLError(err, nil)
		}

		type savedHold struct {
			uid  string
			meta string
		}
		holdsToWrite := make([]savedHold, 0, len(input.EventUIDs))
		for _, evUID := range input.EventUIDs {
			var sourceHash, envRaw string
			rowErr := tx.QueryRowContext(ctx,
				`SELECT source_hash, envelope FROM federation_relay_outbox
				 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND acknowledged=0`,
				input.RelayBindingUID, db.RelayStreamEvent, input.RelayResetEpoch, evUID,
			).Scan(&sourceHash, &envRaw)
			if errors.Is(rowErr, sql.ErrNoRows) {
				var alreadyHeld bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, db.RelayHeldOutboxKey(projectUID, evUID)).Scan(&alreadyHeld); err != nil {
					return mapSQLError(err, nil)
				}
				if !alreadyHeld {
					return fmt.Errorf("%w: held relay outbox row %s not found", db.ErrNotFound, evUID)
				}
				continue
			}
			if rowErr != nil {
				return fmt.Errorf("read relay outbox row %s: %w", evUID, mapSQLError(rowErr, nil))
			}
			var env db.RelayEnvelope
			if err := json.Unmarshal([]byte(envRaw), &env); err != nil {
				return fmt.Errorf("decode relay outbox envelope %s: %w", evUID, err)
			}
			rec := db.RelayHeldOutboxRecord{
				BindingUID: input.RelayBindingUID,
				Stream:     db.RelayStreamEvent,
				ResetEpoch: input.RelayResetEpoch,
				SourceUID:  evUID,
				SourceHash: sourceHash,
				Envelope:   env,
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			holdsToWrite = append(holdsToWrite, savedHold{uid: evUID, meta: string(raw)})
		}

		var existing db.FederationQuarantine
		var foundExisting bool
		if mergeQuarantineID > 0 {
			q, qErr := scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE id=$1 AND project_id=$2 AND direction=$3 AND skipped_at IS NULL`,
				mergeQuarantineID, input.ProjectID, string(input.Direction)))
			if qErr == nil {
				existing = q
				foundExisting = true
			} else if !errors.Is(qErr, db.ErrNotFound) {
				return qErr
			}
		}
		if !foundExisting {
			q, qErr := scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE project_id=$1 AND direction=$2 AND first_event_id=$3 AND skipped_at IS NULL`,
				input.ProjectID, string(input.Direction), input.FirstEventID))
			if qErr == nil {
				existing = q
				foundExisting = true
			} else if !errors.Is(qErr, db.ErrNotFound) {
				return qErr
			}
		}

		if foundExisting {
			mergedUIDs := append([]string(nil), existing.EventUIDs...)
			for _, u := range input.EventUIDs {
				if !slices.Contains(mergedUIDs, u) {
					mergedUIDs = append(mergedUIDs, u)
				}
			}
			encodedUIDs, err := json.Marshal(mergedUIDs)
			if err != nil {
				return err
			}
			lastID := max(existing.LastEventID, input.LastEventID)
			errMsg := existing.Error
			if errMsg == "" {
				errMsg = input.Error
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE federation_quarantine SET last_event_id=$1, event_uids=$2, error=$3 WHERE id=$4`,
				lastID, string(encodedUIDs), errMsg, existing.ID); err != nil {
				return mapSQLError(err, nil)
			}
			out, err = scanFederationQuarantine(tx.QueryRowContext(ctx, federationQuarantineSelect+` WHERE id=$1`, existing.ID))
			if err != nil {
				return err
			}
		} else {
			encodedUIDs, err := json.Marshal(input.EventUIDs)
			if err != nil {
				return fmt.Errorf("encode federation quarantine event uids: %w", err)
			}
			res, err := tx.ExecContext(ctx, `
				INSERT INTO federation_quarantine(
					project_id, direction, first_event_id, last_event_id, event_uids, error, created_at
				)
				SELECT $1, $2, $3, $4, $5, $6, $7
				WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = $1)`,
				input.ProjectID, string(input.Direction), input.FirstEventID, input.LastEventID, string(encodedUIDs),
				input.Error, storedTime(input.CreatedAt))
			if err != nil {
				return mapSQLError(err, nil)
			}
			rowsAffected, err := res.RowsAffected()
			if err != nil || rowsAffected == 0 {
				return db.ErrNotFound
			}
			out, err = scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE project_id=$1 AND direction=$2 AND first_event_id=$3 AND skipped_at IS NULL`,
				input.ProjectID, string(input.Direction), input.FirstEventID))
			if err != nil {
				return err
			}
		}

		for _, h := range holdsToWrite {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`,
				db.RelayHeldOutboxKey(projectUID, h.uid), h.meta); err != nil {
				return mapSQLError(err, nil)
			}
		}
		for _, evUID := range input.EventUIDs {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND acknowledged=0`,
				input.RelayBindingUID, db.RelayStreamEvent, input.RelayResetEpoch, evUID,
			); err != nil {
				return mapSQLError(err, nil)
			}
		}
		return nil
	})
	return out, err
}

// DeferRelayOutboxEvents atomically moves specified unacknowledged outbox rows
// to fresh tail sequence IDs (preserving exact immutable bodies and paths) so
// interleaved task groups can be tested atomically without splitting a task.
func (s *Store) DeferRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64, sourceUIDs []string) error {
	if len(sourceUIDs) == 0 {
		return nil
	}
	return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := s.upstreamRelayGrantTx(ctx, tx, bindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || grant.RelayResetEpoch != epoch {
			return db.ErrNotFound
		}
		type rowItem struct {
			id         int64
			projectUID string
			sourceUID  string
			sourceHash string
			env        db.RelayEnvelope
		}
		var rows []rowItem
		for _, uid := range sourceUIDs {
			var item rowItem
			var raw string
			err := tx.QueryRowContext(ctx,
				`SELECT id, project_uid, source_uid, source_hash, envelope
				 FROM federation_relay_outbox
				 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND acknowledged=0`,
				bindingUID, db.RelayStreamEvent, epoch, uid,
			).Scan(&item.id, &item.projectUID, &item.sourceUID, &item.sourceHash, &raw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return mapSQLError(err, nil)
			}
			if err := json.Unmarshal([]byte(raw), &item.env); err != nil {
				return err
			}
			rows = append(rows, item)
		}
		slices.SortFunc(rows, func(a, b rowItem) int {
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
		for _, item := range rows {
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_outbox WHERE id=$1 AND acknowledged=0`, item.id); err != nil {
				return mapSQLError(err, nil)
			}
			requeueCtx := feddb.WithRelayForwardPath(ctx, item.env.Path)
			if err := queueRelayBodyTx(requeueCtx, tx, *grant.ProjectID, item.projectUID, db.RelayStreamEvent, item.sourceUID, item.sourceHash, item.env.Body, s.instanceUID, grant); err != nil {
				return mapSQLError(err, nil)
			}
		}
		return nil
	})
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
		return err
	}
	c := binding.RelayConfig
	grant, err := s.upstreamRelayGrantTx(ctx, tx, c.BindingUID)
	if err != nil {
		return err
	}
	for _, evUID := range eventUIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4)`,
			c.BindingUID, db.RelayStreamEvent, c.ResetEpoch, evUID,
		).Scan(&exists); err != nil {
			return err
		}
		if exists {
			_, _ = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.RelayHeldOutboxKey(projectUID, evUID))
			continue
		}
		var heldRaw string
		hErr := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayHeldOutboxKey(projectUID, evUID)).Scan(&heldRaw)
		if hErr == nil {
			var rec db.RelayHeldOutboxRecord
			if err := json.Unmarshal([]byte(heldRaw), &rec); err != nil {
				return fmt.Errorf("decode held relay outbox %s: %w", evUID, err)
			}
			requeueCtx := feddb.WithRelayForwardPath(ctx, rec.Envelope.Path)
			if err := queueRelayBodyTx(requeueCtx, tx, projectID, projectUID, db.RelayStreamEvent, rec.SourceUID, rec.SourceHash, rec.Envelope.Body, s.instanceUID, grant); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.RelayHeldOutboxKey(projectUID, evUID)); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(hErr, sql.ErrNoRows) {
			return hErr
		}
		ev, err := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, evUID))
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
		if err := queueRelayBodyTx(ctx, tx, projectID, projectUID, db.RelayStreamEvent, source.EventUID, source.ContentHash, body, s.instanceUID, grant); err != nil {
			return err
		}
	}
	return nil
}

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, _ string, bindingUID string, epoch int64, originUID string) ([]db.RemoteEvent, bool, error) {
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
		`SELECT source_uid FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch<=$3 AND acknowledged=0 ORDER BY id ASC`,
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
			return nil, false, mapSQLError(err, nil)
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, false, mapSQLError(err, nil)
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

func (b relayResetBackend) RetireLocalRelayOutbox(ctx context.Context, bindingUID string, throughEpoch int64) error {
	_, err := b.tx.ExecContext(ctx,
		`UPDATE federation_relay_outbox SET emitted=1, acknowledged=1 WHERE binding_uid=$1 AND reset_epoch<=$2 AND acknowledged=0`,
		bindingUID, throughEpoch,
	)
	return mapSQLError(err, nil)
}

func (b relayResetBackend) RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, event db.RemoteEvent) error {
	if err := b.InsertRelayResetEvent(ctx, projectID, event); err != nil {
		return err
	}
	stored, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, event.EventUID))
	if err == nil {
		if err := b.d.retainPendingCreationTx(ctx, b.tx, stored); err != nil {
			return mapSQLError(err, nil)
		}
	}
	body, err := db.EncodeRelaySourceEvent(event)
	if err != nil {
		return err
	}
	return mapSQLError(queueRelayBodyTx(ctx, b.tx, projectID, projectUID, db.RelayStreamEvent, event.EventUID, event.ContentHash, body, b.d.instanceUID), nil)
}

func (b relayResetBackend) HasRelayHeldOutbox(ctx context.Context, projectUID string) (bool, error) {
	ok, err := feddb.HasRelayHeldOutboxTx(ctx, b.tx, projectUID)
	return ok, mapSQLError(err, nil)
}

func (b relayResetBackend) HasNonHeldRelayQuarantine(ctx context.Context, projectID int64, projectUID string) (bool, error) {
	ok, err := feddb.HasNonHeldRelayQuarantineTx(ctx, b.tx, projectID, projectUID)
	return ok, mapSQLError(err, nil)
}

func (b relayResetBackend) AdvanceRelayHeldOutboxEpoch(ctx context.Context, projectUID, bindingUID string, newEpoch int64) error {
	return mapSQLError(feddb.AdvanceRelayHeldOutboxEpochTx(ctx, b.tx, projectUID, bindingUID, newEpoch), nil)
}
