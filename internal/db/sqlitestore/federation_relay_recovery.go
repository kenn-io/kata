package sqlitestore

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

// RelayCheckpointMetadata returns the installed checkpoint's root manifest epoch
// and any recorded root-rollback epoch.
func (d *Store) RelayCheckpointMetadata(ctx context.Context, projectUID string) (int64, int64, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayCheckpointMetadataTx(ctx, tx, projectUID)
}

// HeldRelayPushEvents decodes durable held-outbox source events for eventUIDs.
func (d *Store) HeldRelayPushEvents(ctx context.Context, projectUID string, eventUIDs []string) ([]db.RemoteEvent, bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.HeldRelayPushEventsTx(ctx, tx, projectUID, eventUIDs)
}

// CountPendingRelayOutboxEvents counts unacknowledged outbound event rows for
// (bindingUID, epoch) without mutating emitted state.
func (d *Store) CountPendingRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (int, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.CountPendingRelayOutboxEventsTx(ctx, tx, bindingUID, epoch)
}

// HoldRelayPushQuarantine atomically records or merges a push quarantine,
// persists each event's immutable outbox envelope in durable hold metadata, and
// removes those unaccepted rows from the active outbox so unrelated tasks can advance.
func (d *Store) HoldRelayPushQuarantine(ctx context.Context, p db.RecordFederationQuarantineParams, mergeQuarantineID int64) (db.FederationQuarantine, error) {
	return retryWrite1(ctx, d, func() (db.FederationQuarantine, error) {
		if err := validateFederationQuarantine(p); err != nil {
			return db.FederationQuarantine{}, err
		}
		if p.Direction != db.FederationQuarantineDirectionPush || p.RelayBindingUID == "" {
			return db.FederationQuarantine{}, db.ErrFederationIngestValidation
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
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, p.ProjectID).Scan(&projectUID); err != nil {
			return db.FederationQuarantine{}, err
		}

		// Save each event's immutable envelope before removing it from outbox.
		type savedHold struct {
			uid  string
			meta string
		}
		holdsToWrite := make([]savedHold, 0, len(p.EventUIDs))
		for _, evUID := range p.EventUIDs {
			var sourceHash, envRaw string
			rowErr := tx.QueryRowContext(ctx,
				`SELECT source_hash, envelope FROM federation_relay_outbox
				 WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=? AND acknowledged=0`,
				p.RelayBindingUID, db.RelayStreamEvent, p.RelayResetEpoch, evUID,
			).Scan(&sourceHash, &envRaw)
			if errors.Is(rowErr, sql.ErrNoRows) {
				var alreadyHeld bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=?)`, db.RelayHeldOutboxKey(projectUID, evUID)).Scan(&alreadyHeld); err != nil {
					return db.FederationQuarantine{}, err
				}
				if !alreadyHeld {
					return db.FederationQuarantine{}, fmt.Errorf("%w: held relay outbox row %s not found", db.ErrNotFound, evUID)
				}
				continue
			}
			if rowErr != nil {
				return db.FederationQuarantine{}, fmt.Errorf("read relay outbox row %s: %w", evUID, rowErr)
			}
			var env db.RelayEnvelope
			if err := json.Unmarshal([]byte(envRaw), &env); err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("decode relay outbox envelope %s: %w", evUID, err)
			}
			rec := db.RelayHeldOutboxRecord{
				BindingUID: p.RelayBindingUID,
				Stream:     db.RelayStreamEvent,
				ResetEpoch: p.RelayResetEpoch,
				SourceUID:  evUID,
				SourceHash: sourceHash,
				Envelope:   env,
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				return db.FederationQuarantine{}, err
			}
			holdsToWrite = append(holdsToWrite, savedHold{uid: evUID, meta: string(raw)})
		}

		// Merge into an existing active push quarantine when requested or on first_event_id match.
		var existing db.FederationQuarantine
		var foundExisting bool
		if mergeQuarantineID > 0 {
			q, qErr := scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE id=? AND project_id=? AND direction=? AND skipped_at IS NULL`,
				mergeQuarantineID, p.ProjectID, string(p.Direction)))
			if qErr == nil {
				existing = q
				foundExisting = true
			} else if !errors.Is(qErr, db.ErrNotFound) {
				return db.FederationQuarantine{}, qErr
			}
		}
		if !foundExisting {
			q, qErr := scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE project_id=? AND direction=? AND first_event_id=? AND skipped_at IS NULL`,
				p.ProjectID, string(p.Direction), p.FirstEventID))
			if qErr == nil {
				existing = q
				foundExisting = true
			} else if !errors.Is(qErr, db.ErrNotFound) {
				return db.FederationQuarantine{}, qErr
			}
		}

		var q db.FederationQuarantine
		if foundExisting {
			mergedUIDs := append([]string(nil), existing.EventUIDs...)
			for _, u := range p.EventUIDs {
				if !slices.Contains(mergedUIDs, u) {
					mergedUIDs = append(mergedUIDs, u)
				}
			}
			encodedUIDs, err := json.Marshal(mergedUIDs)
			if err != nil {
				return db.FederationQuarantine{}, err
			}
			lastID := max(existing.LastEventID, p.LastEventID)
			errMsg := existing.Error
			if errMsg == "" {
				errMsg = p.Error
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE federation_quarantine SET last_event_id=?, event_uids=?, error=? WHERE id=?`,
				lastID, string(encodedUIDs), errMsg, existing.ID); err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("merge relay push quarantine: %w", err)
			}
			q, err = scanFederationQuarantine(tx.QueryRowContext(ctx, federationQuarantineSelect+` WHERE id=?`, existing.ID))
			if err != nil {
				return db.FederationQuarantine{}, err
			}
		} else {
			encodedUIDs, err := json.Marshal(p.EventUIDs)
			if err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("encode federation quarantine event uids: %w", err)
			}
			res, err := tx.ExecContext(ctx, `
				INSERT INTO federation_quarantine(
					project_id, direction, first_event_id, last_event_id, event_uids, error, created_at
				)
				SELECT ?, ?, ?, ?, ?, ?, ?
				WHERE EXISTS (SELECT 1 FROM federation_bindings WHERE project_id = ?)`,
				p.ProjectID, string(p.Direction), p.FirstEventID, p.LastEventID, string(encodedUIDs),
				p.Error, p.CreatedAt.UTC().Format(sqliteTimeFormat), p.ProjectID)
			if err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("hold relay push quarantine: %w", err)
			}
			rowsAffected, err := res.RowsAffected()
			if err != nil || rowsAffected == 0 {
				return db.FederationQuarantine{}, db.ErrNotFound
			}
			q, err = scanFederationQuarantine(tx.QueryRowContext(ctx,
				federationQuarantineSelect+` WHERE project_id=? AND direction=? AND first_event_id=? AND skipped_at IS NULL`,
				p.ProjectID, string(p.Direction), p.FirstEventID))
			if err != nil {
				return db.FederationQuarantine{}, err
			}
		}

		for _, h := range holdsToWrite {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				db.RelayHeldOutboxKey(projectUID, h.uid), h.meta); err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("persist held relay outbox %s: %w", h.uid, err)
			}
		}
		for _, evUID := range p.EventUIDs {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=? AND acknowledged=0`,
				p.RelayBindingUID, db.RelayStreamEvent, p.RelayResetEpoch, evUID,
			); err != nil {
				return db.FederationQuarantine{}, fmt.Errorf("remove held relay outbox event %s: %w", evUID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return db.FederationQuarantine{}, err
		}
		return q, nil
	})
}

// DeferRelayOutboxEvents atomically moves specified unacknowledged outbox rows
// to fresh tail sequence IDs (preserving exact immutable bodies and paths) so
// interleaved task groups can be tested atomically without splitting a task.
func (d *Store) DeferRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64, sourceUIDs []string) error {
	if len(sourceUIDs) == 0 {
		return nil
	}
	return d.RetryTransient(ctx, func() error {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := d.upstreamRelayGrantTx(ctx, tx, bindingUID)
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
				 WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=? AND acknowledged=0`,
				bindingUID, db.RelayStreamEvent, epoch, uid,
			).Scan(&item.id, &item.projectUID, &item.sourceUID, &item.sourceHash, &raw)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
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
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_outbox WHERE id=? AND acknowledged=0`, item.id); err != nil {
				return err
			}
			requeueCtx := feddb.WithRelayForwardPath(ctx, item.env.Path)
			if err := queueRelayBodyTx(requeueCtx, tx, *grant.ProjectID, item.projectUID, db.RelayStreamEvent, item.sourceUID, item.sourceHash, item.env.Body, d.instanceUID, grant); err != nil {
				return err
			}
		}
		return tx.Commit()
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
	grant, err := d.upstreamRelayGrantTx(ctx, tx, c.BindingUID)
	if err != nil {
		return err
	}
	for _, evUID := range eventUIDs {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND source_uid=?)`,
			c.BindingUID, db.RelayStreamEvent, c.ResetEpoch, evUID,
		).Scan(&exists); err != nil {
			return err
		}
		if exists {
			_, _ = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, db.RelayHeldOutboxKey(projectUID, evUID))
			continue
		}
		// Prefer the durable immutable held outbox record (survives source history compaction).
		var heldRaw string
		hErr := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, db.RelayHeldOutboxKey(projectUID, evUID)).Scan(&heldRaw)
		if hErr == nil {
			var rec db.RelayHeldOutboxRecord
			if err := json.Unmarshal([]byte(heldRaw), &rec); err != nil {
				return fmt.Errorf("decode held relay outbox %s: %w", evUID, err)
			}
			requeueCtx := feddb.WithRelayForwardPath(ctx, rec.Envelope.Path)
			if err := queueRelayBodyTx(requeueCtx, tx, projectID, projectUID, db.RelayStreamEvent, rec.SourceUID, rec.SourceHash, rec.Envelope.Body, d.instanceUID, grant); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, db.RelayHeldOutboxKey(projectUID, evUID)); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(hErr, sql.ErrNoRows) {
			return hErr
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
		if err := queueRelayBodyTx(ctx, tx, projectID, projectUID, db.RelayStreamEvent, source.EventUID, source.ContentHash, body, d.instanceUID, grant); err != nil {
			return err
		}
	}
	return nil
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

func (b relayResetBackend) HasRelayHeldOutbox(ctx context.Context, projectUID string) (bool, error) {
	return feddb.HasRelayHeldOutboxTx(ctx, b.tx, projectUID)
}

func (b relayResetBackend) HasNonHeldRelayQuarantine(ctx context.Context, projectID int64, projectUID string) (bool, error) {
	return feddb.HasNonHeldRelayQuarantineTx(ctx, b.tx, projectID, projectUID)
}

func (b relayResetBackend) AdvanceRelayHeldOutboxEpoch(ctx context.Context, projectUID, bindingUID string, newEpoch int64) error {
	return feddb.AdvanceRelayHeldOutboxEpochTx(ctx, b.tx, projectUID, bindingUID, newEpoch)
}
