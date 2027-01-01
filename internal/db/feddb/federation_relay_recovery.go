package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// RelayBindingCursorStateTx reads durable outbox and inbox stream positions for
// one relay hop at one reset epoch.
func RelayBindingCursorStateTx(ctx context.Context, tx db.Transaction, bindingUID string, epoch int64) (db.RelayCursorState, error) {
	var state db.RelayCursorState
	queryCursor := func(stream string) (emitted, acked, accepted, head int64, err error) {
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
			return 0, 0, 0, 0, err
		}
		if err = tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(id), 0)
			 FROM federation_relay_outbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`,
			bindingUID, stream, epoch,
		).Scan(&head); err != nil {
			return 0, 0, 0, 0, err
		}
		head = max(head, emitted, acked)
		return emitted, acked, accepted, head, nil
	}
	var err error
	state.EventEmitted, state.EventAcknowledged, state.EventAccepted, state.EventHead, err = queryCursor(db.RelayStreamEvent)
	if err != nil {
		return db.RelayCursorState{}, fmt.Errorf("read relay event cursor state: %w", err)
	}
	state.ReceiptEmitted, state.ReceiptAcknowledged, state.ReceiptAccepted, state.ReceiptHead, err = queryCursor(db.RelayStreamReceipt)
	if err != nil {
		return db.RelayCursorState{}, fmt.Errorf("read relay receipt cursor state: %w", err)
	}
	return state, nil
}

// RelayRootRollbackStateTx checks whether a spoke holds root-authored events or
// displaced receipts past the restored root hub's current outbox head, without
// any sibling-relay events awaiting their author relay or local blockers that
// would reject installing a fresh reset checkpoint.
func RelayRootRollbackStateTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, bindingUID, authorityUID string, epoch, hubEventHead, hubReceiptHead int64) (db.RelayRootRollbackInfo, error) {
	var info db.RelayRootRollbackInfo
	// Do not ask the hub to advance reset_epoch while earlier-epoch outbox rows,
	// downstream deliveries, or open claim requests would block InstallRelayReset.
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM federation_relay_outbox
			WHERE project_uid=$1 AND acknowledged=0
			  AND ((binding_uid=$2 AND reset_epoch<>$3) OR binding_uid<>$2)
		) OR EXISTS(
			SELECT 1 FROM pending_claim_requests
			WHERE project_id=$4 AND rejected_at IS NULL AND resolved_at IS NULL
		)`,
		projectUID, bindingUID, epoch, projectID,
	).Scan(&blocked); err != nil {
		return info, fmt.Errorf("check relay root rollback blockers: %w", err)
	}
	if blocked {
		return info, nil
	}
	// Check alive displaced receipt witnesses first.
	prefix := db.DisplacedRelayReceiptPrefix + projectUID + "."
	wRows, err := tx.QueryContext(ctx, `SELECT value FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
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

	// Check excess accepted inbox rows past the restored hub's outbox heads.
	checkStream := func(stream string, hubHead int64) (bool, int, error) {
		rows, err := tx.QueryContext(ctx,
			`SELECT envelope FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4
			 ORDER BY sequence ASC`,
			bindingUID, stream, epoch, hubHead,
		)
		if err != nil {
			return false, 0, err
		}
		count := 0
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

	okEvents, excessEvents, err := checkStream(db.RelayStreamEvent, hubEventHead)
	if err != nil {
		return info, fmt.Errorf("inspect excess relay inbox events: %w", err)
	}
	if !okEvents {
		return db.RelayRootRollbackInfo{}, nil
	}
	okReceipts, excessReceipts, err := checkStream(db.RelayStreamReceipt, hubReceiptHead)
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

// PendingRelayOutboxSourceUIDsTx returns unacknowledged outbound event source
// UIDs without mutating emitted state.
func PendingRelayOutboxSourceUIDsTx(ctx context.Context, tx *sql.Tx, bindingUID string, epoch int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT source_uid FROM federation_relay_outbox
		 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0
		 ORDER BY id ASC`,
		bindingUID, db.RelayStreamEvent, epoch,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending relay outbox source uids: %w", err)
	}
	var out []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}
