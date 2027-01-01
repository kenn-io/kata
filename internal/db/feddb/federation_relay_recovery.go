package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/kata/internal/db"
)

func hasRelayResetRollbackBlockerTx(ctx context.Context, tx db.Transaction, projectID int64, bindingUID string, epoch int64) (bool, error) {
	var blocked bool
	// Both outbox checks probe idx_relay_outbox_pending starting on binding_uid
	// and stream; filtering federation_enrollments by project_id first avoids
	// scanning other projects' pending rows on leaf spokes.
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM federation_relay_outbox
			WHERE binding_uid=$1
			  AND stream IN ('events','receipts','artifacts')
			  AND reset_epoch<>$2
			  AND acknowledged=0
		) OR EXISTS(
			SELECT 1 FROM federation_enrollments e
			WHERE e.project_id=$3
			  AND e.relay_protocol_version=1
			  AND e.revoked_at IS NULL
			  AND EXISTS(
			      SELECT 1 FROM federation_relay_outbox o
			      WHERE o.binding_uid=e.relay_binding_uid
			        AND o.stream IN ('events','receipts','artifacts')
			        AND o.reset_epoch=e.relay_reset_epoch
			        AND o.acknowledged=0
			  )
		) OR EXISTS(
			SELECT 1 FROM pending_claim_requests
			WHERE project_id=$3 AND rejected_at IS NULL AND resolved_at IS NULL
		)`,
		bindingUID, epoch, projectID,
	).Scan(&blocked)
	return blocked, err
}

// RelayCheckpointMetadataTx reads the root manifest epoch of the installed
// checkpoint and any recorded root-rollback epoch using exact PK lookups.
func RelayCheckpointMetadataTx(ctx context.Context, tx db.Transaction, projectUID string) (installedRootEpoch, rollbackRootEpoch int64, err error) {
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetMetadataPrefix+projectUID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}
	if err == nil {
		var cp db.RelayResetCheckpoint
		if json.Unmarshal([]byte(raw), &cp) == nil {
			installedRootEpoch = cp.Manifest.ResetEpoch
		}
	}
	var rawRollback string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayRootRollbackKey(projectUID)).Scan(&rawRollback)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return installedRootEpoch, 0, err
	}
	if err == nil {
		rollbackRootEpoch, _ = strconv.ParseInt(rawRollback, 10, 64)
	}
	return installedRootEpoch, rollbackRootEpoch, nil
}

// HeldRelayPushEventsTx decodes durable held-outbox source events for eventUIDs
// via exact primary-key meta lookups. Reports ok=false if any UID is absent.
func HeldRelayPushEventsTx(ctx context.Context, tx db.Transaction, projectUID string, eventUIDs []string) ([]db.RemoteEvent, bool, error) {
	if len(eventUIDs) == 0 {
		return nil, false, nil
	}
	out := make([]db.RemoteEvent, 0, len(eventUIDs))
	for _, uid := range eventUIDs {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayHeldOutboxKey(projectUID, uid)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		var rec db.RelayHeldOutboxRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, false, err
		}
		ev, err := db.DecodeRelaySourceEvent(rec.Envelope.Body)
		if err != nil {
			return nil, false, err
		}
		out = append(out, ev)
	}
	return out, true, nil
}

// RelayBindingCursorStateTx reads durable outbox and inbox stream positions and
// endpoint digests for one relay hop at one reset epoch using indexed lookups.
func RelayBindingCursorStateTx(ctx context.Context, tx *sql.Tx, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	var state db.RelayCursorState
	queryStream := func(stream string) (emitted, acked, accepted, head int64, headDigest, acceptedDigest string, err error) {
		err = tx.QueryRowContext(ctx,
			`SELECT emitted_through, acknowledged_through, accepted_through
			 FROM federation_relay_cursors
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`,
			bindingUID, stream, epoch,
		).Scan(&emitted, &acked, &accepted)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		if err != nil {
			return 0, 0, 0, 0, "", "", err
		}
		// Highest unacknowledged row uses idx_relay_outbox_pending without a full stream scan.
		var pendingID int64
		var pendingRaw string
		pErr := tx.QueryRowContext(ctx,
			`SELECT id, envelope
			 FROM federation_relay_outbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0
			 ORDER BY id DESC LIMIT 1`,
			bindingUID, stream, epoch,
		).Scan(&pendingID, &pendingRaw)
		if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
			return 0, 0, 0, 0, "", "", pErr
		}
		head = max(emitted, acked)
		if pErr == nil && pendingID >= head {
			head = pendingID
			var env db.RelayEnvelope
			if json.Unmarshal([]byte(pendingRaw), &env) == nil {
				headDigest = env.Digest
			}
		} else if head > 0 {
			var raw string
			hErr := tx.QueryRowContext(ctx,
				`SELECT envelope
				 FROM federation_relay_outbox
				 WHERE id=$1 AND binding_uid=$2 AND stream=$3 AND reset_epoch=$4`,
				head, bindingUID, stream, epoch,
			).Scan(&raw)
			if hErr != nil && !errors.Is(hErr, sql.ErrNoRows) {
				return 0, 0, 0, 0, "", "", hErr
			}
			if hErr == nil {
				var env db.RelayEnvelope
				if json.Unmarshal([]byte(raw), &env) == nil {
					headDigest = env.Digest
				}
			}
		}
		if accepted > 0 && stream == db.RelayStreamEvent {
			aErr := tx.QueryRowContext(ctx,
				`SELECT envelope_digest
				 FROM federation_relay_inbox
				 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence=$4`,
				bindingUID, stream, epoch, accepted,
			).Scan(&acceptedDigest)
			if aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
				return 0, 0, 0, 0, "", "", aErr
			}
		}
		return emitted, acked, accepted, head, headDigest, acceptedDigest, nil
	}
	var err error
	state.EventEmitted, state.EventAcknowledged, state.EventAccepted, state.EventHead, state.EventHeadDigest, state.EventAcceptedDigest, err = queryStream(db.RelayStreamEvent)
	if err != nil {
		return db.RelayCursorState{}, fmt.Errorf("read relay event cursor state: %w", err)
	}
	_, state.ReceiptAcknowledged, state.ReceiptAccepted, state.ReceiptHead, state.ReceiptHeadDigest, _, err = queryStream(db.RelayStreamReceipt)
	if err != nil {
		return db.RelayCursorState{}, fmt.Errorf("read relay receipt cursor state: %w", err)
	}
	return state, nil
}

// RelayOutboxDigestAtTx reads the envelope digest of one outbox row by PK.
func RelayOutboxDigestAtTx(ctx context.Context, tx db.Transaction, bindingUID, stream string, epoch, sequence int64) (string, bool, error) {
	if sequence <= 0 {
		return "", false, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT envelope FROM federation_relay_outbox
		 WHERE id=$1 AND binding_uid=$2 AND stream=$3 AND reset_epoch=$4`,
		sequence, bindingUID, stream, epoch,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var env db.RelayEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return "", false, err
	}
	return env.Digest, true, nil
}

// RelayRootRollbackStateTx checks whether a spoke holds root-authored events,
// displaced receipts, or same-sequence replacement collisions past a restored
// root hub, without any sibling-relay events awaiting their author relay or
// local blockers that would refuse InstallRelayReset.
func RelayRootRollbackStateTx(ctx context.Context, tx *sql.Tx, q db.RelayRootRollbackQuery, authorityUID string) (db.RelayRootRollbackInfo, error) {
	var info db.RelayRootRollbackInfo
	// Do not ask the hub to advance reset_epoch while earlier-epoch upstream
	// rows, active non-superseded downstream deliveries, or open claim requests
	// would block InstallRelayReset.
	blocked, err := hasRelayResetRollbackBlockerTx(ctx, tx, q.ProjectID, q.BindingUID, q.Epoch)
	if err != nil {
		return info, fmt.Errorf("check relay root rollback blockers: %w", err)
	}
	if blocked {
		return info, nil
	}

	// 1. Check alive displaced receipt witnesses via an indexed PK range scan
	// on meta(key); ULIDs lie strictly within ['0', 'Z...Z'] in both BINARY/C
	// and UTF-8 collations.
	prefix := db.DisplacedRelayReceiptPrefix + q.ProjectUID + "."
	wRows, err := tx.QueryContext(ctx,
		`SELECT value FROM meta WHERE key >= $1 AND key <= $2`,
		prefix+"0", prefix+"ZZZZZZZZZZZZZZZZZZZZZZZZZZ")
	if err != nil {
		return info, fmt.Errorf("read displaced relay receipts: %w", err)
	}
	var witnesses []db.DisplacedRelayReceipt
	for wRows.Next() {
		var raw string
		if err := wRows.Scan(&raw); err != nil {
			_ = wRows.Close()
			return info, err
		}
		var w db.DisplacedRelayReceipt
		if err := json.Unmarshal([]byte(raw), &w, json.RejectUnknownMembers(true)); err != nil {
			_ = wRows.Close()
			return info, err
		}
		witnesses = append(witnesses, w)
	}
	if err := wRows.Err(); err != nil {
		_ = wRows.Close()
		return info, err
	}
	if err := wRows.Close(); err != nil {
		return info, err
	}
	for _, w := range witnesses {
		alive, err := DisplacedRelayReceiptAlive(ctx, tx, w)
		if err != nil {
			return info, err
		}
		if !alive {
			continue
		}
		if w.Receipt.IngressInstanceUID != w.Receipt.AuthorityUID {
			return db.RelayRootRollbackInfo{}, nil
		}
		info.RootOnlyCount++
	}

	// 2. Check excess accepted inbox rows past the restored hub's outbox heads
	// AND same-sequence replacement digests at the hub's current head.
	checkStream := func(stream string, hubHead int64, hubDigest string) (bool, int, error) {
		count := 0
		if hubHead > 0 && hubDigest != "" {
			var localDigest, raw string
			err := tx.QueryRowContext(ctx,
				`SELECT envelope_digest, envelope FROM federation_relay_inbox
				 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence=$4`,
				q.BindingUID, stream, q.Epoch, hubHead,
			).Scan(&localDigest, &raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, 0, err
			}
			if err == nil && localDigest != hubDigest {
				var env db.RelayEnvelope
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					return false, 0, err
				}
				switch stream {
				case db.RelayStreamEvent:
					source, err := db.DecodeRelaySourceEvent(env.Body)
					if err != nil {
						return false, 0, err
					}
					if source.OriginInstanceUID != authorityUID {
						return false, 0, nil
					}
				case db.RelayStreamReceipt:
					var receipt db.AttributionReceipt
					if err := json.Unmarshal(env.Body, &receipt); err != nil {
						return false, 0, err
					}
					if receipt.IngressInstanceUID != receipt.AuthorityUID {
						return false, 0, nil
					}
				}
				count++
			}
		}

		rows, err := tx.QueryContext(ctx,
			`SELECT envelope FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4
			 ORDER BY sequence ASC`,
			q.BindingUID, stream, q.Epoch, hubHead,
		)
		if err != nil {
			return false, 0, err
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return false, 0, err
			}
			var env db.RelayEnvelope
			if err := json.Unmarshal([]byte(raw), &env); err != nil {
				_ = rows.Close()
				return false, 0, err
			}
			switch stream {
			case db.RelayStreamEvent:
				source, err := db.DecodeRelaySourceEvent(env.Body)
				if err != nil {
					_ = rows.Close()
					return false, 0, err
				}
				if source.OriginInstanceUID != authorityUID {
					_ = rows.Close()
					return false, 0, nil
				}
			case db.RelayStreamReceipt:
				var receipt db.AttributionReceipt
				if err := json.Unmarshal(env.Body, &receipt); err != nil {
					_ = rows.Close()
					return false, 0, err
				}
				if receipt.IngressInstanceUID != receipt.AuthorityUID {
					_ = rows.Close()
					return false, 0, nil
				}
			}
			count++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, 0, err
		}
		if err := rows.Close(); err != nil {
			return false, 0, err
		}
		return true, count, nil
	}

	okEvents, excessEvents, err := checkStream(db.RelayStreamEvent, q.HubEventHead, q.HubEventDigest)
	if err != nil {
		return info, fmt.Errorf("inspect excess relay inbox events: %w", err)
	}
	if !okEvents {
		return db.RelayRootRollbackInfo{}, nil
	}
	okReceipts, excessReceipts, err := checkStream(db.RelayStreamReceipt, q.HubReceiptHead, q.HubReceiptDigest)
	if err != nil {
		return info, fmt.Errorf("inspect excess relay inbox receipts: %w", err)
	}
	if !okReceipts {
		return db.RelayRootRollbackInfo{}, nil
	}
	info.RootOnlyCount += excessEvents + excessReceipts
	info.HasRootOnlyRollback = info.RootOnlyCount > 0
	return info, nil
}

// RecordRelayCheckpointOmissionsTx compares a restored root's re-created
// recovery checkpoint provenance against local live root receipts, persists
// displaced receipt witnesses for any non-local omissions, and reports whether
// only root-authored events were omitted and no local reset blocker is active.
func RecordRelayCheckpointOmissionsTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, bindingUID string, epoch int64, localInstanceUID string, checkpointReceiptUIDs map[string]struct{}) (bool, error) {
	// Synthetic state-capture records from the spoke's previously installed
	// checkpoint (such as capture-time project.metadata_updated or
	// issue.snapshot events) receive fresh event UIDs whenever a restored root
	// regenerates its epoch checkpoint; exclude them so only real omitted
	// history triggers rollback reconciliation.
	syntheticUIDs := map[string]struct{}{}
	var rawInstalled string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetMetadataPrefix+projectUID).Scan(&rawInstalled); err == nil {
		var installed db.RelayResetCheckpoint
		if json.Unmarshal([]byte(rawInstalled), &installed) == nil {
			var entities [][]byte
			if json.Unmarshal(installed.Snapshot.Entities, &entities) == nil {
				for _, rawEnt := range entities {
					if ev, dErr := db.DecodeRelaySourceEvent(rawEnt); dErr == nil && ev.EventUID != "" {
						syntheticUIDs[ev.EventUID] = struct{}{}
					}
				}
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read installed relay reset checkpoint: %w", err)
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT p.event_uid, p.receipt, e.type, COALESCE(ep.kind, ''), COALESCE(ep.entity_uid, '')
		 FROM federation_event_provenance p
		 JOIN events e ON e.uid = p.event_uid AND e.project_id = $1
		 LEFT JOIN federation_entity_provenance ep
		   ON ep.project_uid = p.project_uid AND ep.event_uid = p.event_uid
		 WHERE p.project_uid = $2`,
		projectID, projectUID,
	)
	if err != nil {
		return false, fmt.Errorf("inspect local provenance against recovery checkpoint: %w", err)
	}
	var witnesses []db.DisplacedRelayReceipt
	rootCount := 0
	siblingCount := 0
	for rows.Next() {
		var evUID, rawReceipt, evType, kind, entityUID string
		if err := rows.Scan(&evUID, &rawReceipt, &evType, &kind, &entityUID); err != nil {
			_ = rows.Close()
			return false, err
		}
		if _, ok := checkpointReceiptUIDs[evUID]; ok {
			continue
		}
		if _, synth := syntheticUIDs[evUID]; synth {
			continue
		}
		switch evType {
		case "project.federation_enabled", "issue.snapshot", "cron.definition_snapshot":
			continue
		}
		var receipt db.AttributionReceipt
		if err := json.Unmarshal([]byte(rawReceipt), &receipt, json.RejectUnknownMembers(true)); err != nil {
			_ = rows.Close()
			return false, err
		}
		if receipt.IngressInstanceUID == localInstanceUID {
			continue
		}
		witnesses = append(witnesses, db.DisplacedRelayReceipt{
			Receipt:   receipt,
			Kind:      kind,
			EntityUID: entityUID,
		})
		if receipt.IngressInstanceUID == receipt.AuthorityUID {
			rootCount++
		} else {
			siblingCount++
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, w := range witnesses {
		raw, err := json.Marshal(w)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			db.DisplacedRelayReceiptKey(projectUID, w.Receipt.EventUID), string(raw),
		); err != nil {
			return false, fmt.Errorf("record displaced relay receipt witness: %w", err)
		}
	}
	if rootCount == 0 || siblingCount > 0 {
		return false, nil
	}
	blocked, err := hasRelayResetRollbackBlockerTx(ctx, tx, projectID, bindingUID, epoch)
	if err != nil {
		return false, fmt.Errorf("check relay root rollback blockers: %w", err)
	}
	return !blocked, nil
}

// RelayHeldOutboxPrefix returns the meta key prefix for held outbox keys of projectUID.
func RelayHeldOutboxPrefix(projectUID string) string {
	return db.RelayHeldOutboxMetadataPrefix + projectUID + "."
}

// HasRelayHeldOutboxTx reports whether projectUID has any held relay push
// outbox records in meta.
func HasRelayHeldOutboxTx(ctx context.Context, tx db.Transaction, projectUID string) (bool, error) {
	prefix := RelayHeldOutboxPrefix(projectUID)
	var exists bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM meta WHERE substr(key,1,length($1))=$1)`,
		prefix,
	).Scan(&exists)
	return exists, err
}

// CountPendingRelayOutboxEventsTx counts unacknowledged outbound event rows
// for (bindingUID, epoch) without marking rows emitted.
func CountPendingRelayOutboxEventsTx(ctx context.Context, tx db.Transaction, bindingUID string, epoch int64) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_relay_outbox
		 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0`,
		bindingUID, db.RelayStreamEvent, epoch,
	).Scan(&count)
	return count, err
}

// AdvanceRelayHeldOutboxEpochTx updates the reset_epoch of held relay push
// outbox records for (projectUID, bindingUID) when a reset checkpoint advances
// the binding to newEpoch while held task quarantines stay isolated.
func AdvanceRelayHeldOutboxEpochTx(ctx context.Context, tx *sql.Tx, projectUID, bindingUID string, newEpoch int64) error {
	prefix := RelayHeldOutboxPrefix(projectUID)
	rows, err := tx.QueryContext(ctx,
		`SELECT key, value FROM meta WHERE substr(key,1,length($1))=$1`,
		prefix)
	if err != nil {
		return err
	}
	type kv struct{ k, v string }
	var items []kv
	for rows.Next() {
		var item kv
		if err := rows.Scan(&item.k, &item.v); err != nil {
			_ = rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range items {
		var rec db.RelayHeldOutboxRecord
		if err := json.Unmarshal([]byte(item.v), &rec); err != nil {
			return err
		}
		if rec.BindingUID != bindingUID || rec.ResetEpoch == newEpoch {
			continue
		}
		rec.ResetEpoch = newEpoch
		raw, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, string(raw), item.k); err != nil {
			return err
		}
	}
	return nil
}

// HasNonHeldRelayQuarantineTx reports whether projectID has any active pull
// quarantine or any active push quarantine not backed by held-outbox metadata.
func HasNonHeldRelayQuarantineTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID string) (bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT direction, event_uids FROM federation_quarantine WHERE project_id=$1 AND skipped_at IS NULL`,
		projectID)
	if err != nil {
		return false, err
	}
	type qRow struct {
		direction string
		uidsRaw   string
	}
	var list []qRow
	for rows.Next() {
		var item qRow
		if err := rows.Scan(&item.direction, &item.uidsRaw); err != nil {
			_ = rows.Close()
			return false, err
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, item := range list {
		if item.direction != string(db.FederationQuarantineDirectionPush) {
			return true, nil
		}
		var uids []string
		if err := json.Unmarshal([]byte(item.uidsRaw), &uids); err != nil || len(uids) == 0 {
			return true, nil
		}
		for _, uid := range uids {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=$1)`, db.RelayHeldOutboxKey(projectUID, uid)).Scan(&exists); err != nil {
				return false, err
			}
			if !exists {
				return true, nil
			}
		}
	}
	return false, nil
}
