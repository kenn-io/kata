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

func hasRelayResetRollbackBlockerTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, bindingUID, authorityUID string, epoch int64) (bool, error) {
	var claimOpen bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM pending_claim_requests
			WHERE project_id=$1 AND rejected_at IS NULL AND resolved_at IS NULL
		)`,
		projectID,
	).Scan(&claimOpen); err != nil || claimOpen {
		return claimOpen, err
	}
	heldUIDs, err := HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
	if err != nil {
		return false, err
	}
	if len(heldUIDs) == 0 {
		var earlierPending bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(
				SELECT 1 FROM federation_relay_outbox
				WHERE binding_uid=$1
				  AND stream IN ('events','receipts','artifacts')
				  AND reset_epoch<>$2
				  AND acknowledged=0
			)`,
			bindingUID, epoch,
		).Scan(&earlierPending); err != nil || earlierPending {
			return earlierPending, err
		}
	} else {
		rows, err := tx.QueryContext(ctx,
			`SELECT stream, source_uid FROM federation_relay_outbox
			 WHERE binding_uid=$1
			   AND stream IN ('events','receipts','artifacts')
			   AND reset_epoch<>$2
			   AND acknowledged=0`,
			bindingUID, epoch,
		)
		if err != nil {
			return false, err
		}
		earlierPending := false
		for rows.Next() {
			var stream, sourceUID string
			if err := rows.Scan(&stream, &sourceUID); err != nil {
				_ = rows.Close()
				return false, err
			}
			if stream != db.RelayStreamEvent || !heldUIDs[sourceUID] {
				earlierPending = true
				break
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if earlierPending {
			return true, nil
		}
	}
	// For downstream enrollments, match RelayDeliverySupersedable: receipts,
	// artifacts, root-receipted events, root-authored events (which came from
	// the root itself and can never be owed back to it), and rows already
	// covered by an earlier forwarded checkpoint do not block rollback recovery
	// when a leaf is offline.
	rows, err := tx.QueryContext(ctx,
		`SELECT e.relay_binding_uid, e.relay_reset_epoch, o.id, o.envelope
		 FROM federation_enrollments e
		 JOIN federation_relay_outbox o
		   ON o.binding_uid=e.relay_binding_uid
		  AND o.stream='events'
		  AND o.reset_epoch=e.relay_reset_epoch
		  AND o.acknowledged=0
		 WHERE e.project_id=$1
		   AND e.relay_protocol_version=1
		   AND e.revoked_at IS NULL
		   AND NOT EXISTS(
		       SELECT 1 FROM federation_event_provenance p
		       WHERE p.project_uid=o.project_uid
		         AND p.event_uid=o.source_uid
		         AND p.content_hash=o.source_hash
		   )
		 ORDER BY e.relay_binding_uid, o.id`,
		projectID,
	)
	if err != nil {
		return false, err
	}
	type downstreamPending struct {
		bindingUID string
		epoch      int64
		maxID      int64
	}
	byBinding := map[string]*downstreamPending{}
	var candidates []*downstreamPending
	for rows.Next() {
		var bUID, rawEnv string
		var bEpoch, rowID int64
		if err := rows.Scan(&bUID, &bEpoch, &rowID, &rawEnv); err != nil {
			_ = rows.Close()
			return false, err
		}
		if authorityUID != "" {
			var env db.RelayEnvelope
			if json.Unmarshal([]byte(rawEnv), &env) == nil && len(env.Path) > 0 && env.Path[0] == authorityUID {
				continue
			}
		}
		entry := byBinding[bUID]
		if entry == nil {
			entry = &downstreamPending{bindingUID: bUID, epoch: bEpoch, maxID: rowID}
			byBinding[bUID] = entry
			candidates = append(candidates, entry)
		} else if rowID > entry.maxID {
			entry.maxID = rowID
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, c := range candidates {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetSupersededMetadataKey(projectUID, c.bindingUID)).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		var superseded db.RelayResetSupersededDeliveries
		if err := json.Unmarshal([]byte(raw), &superseded, json.RejectUnknownMembers(true)); err != nil {
			return false, err
		}
		if superseded.Epoch != c.epoch || c.maxID > superseded.ThroughID {
			return true, nil
		}
	}
	return false, nil
}

// RecordRelayPendingReplacementRootEpochTx durably records the highest
// minimum root manifest epoch still owed by a pending replacement checkpoint.
func RecordRelayPendingReplacementRootEpochTx(ctx context.Context, tx db.Transaction, projectUID string, minRootEpoch int64) error {
	if projectUID == "" || minRootEpoch <= 0 {
		return nil
	}
	existing, err := RelayPendingReplacementRootEpochTx(ctx, tx, projectUID)
	if err != nil {
		return err
	}
	if existing >= minRootEpoch {
		return nil
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		db.RelayPendingReplacementRootEpochKey(projectUID), strconv.FormatInt(minRootEpoch, 10))
	return err
}

// RelayPendingReplacementRootEpochTx reads the minimum root manifest epoch
// still owed by a pending replacement checkpoint for projectUID, or zero.
func RelayPendingReplacementRootEpochTx(ctx context.Context, tx db.Transaction, projectUID string) (int64, error) {
	if projectUID == "" {
		return 0, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayPendingReplacementRootEpochKey(projectUID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed <= 0 {
		return 0, nil
	}
	return parsed, nil
}

// RelayRootRollbackActiveTx reports whether projectUID's currently installed
// root checkpoint carries an active root-rollback marker. It checks the small
// rollback marker row first so ordinary metadata polls never read or decode the
// full checkpoint snapshot.
func RelayRootRollbackActiveTx(ctx context.Context, tx db.Transaction, projectUID string) (bool, error) {
	if projectUID == "" {
		return false, nil
	}
	var rawRollback string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayRootRollbackKey(projectUID)).Scan(&rawRollback)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rollbackEpoch, parseErr := strconv.ParseInt(rawRollback, 10, 64)
	if parseErr != nil || rollbackEpoch <= 0 {
		return false, nil
	}
	var rawCheckpoint string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetMetadataPrefix+projectUID).Scan(&rawCheckpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var header struct {
		Manifest struct {
			ResetEpoch int64 `json:"reset_epoch"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal([]byte(rawCheckpoint), &header); err != nil {
		return false, nil
	}
	return header.Manifest.ResetEpoch == rollbackEpoch, nil
}

// RelayCheckpointMetadataTx reads the root manifest epoch and entity set of
// the installed checkpoint and any recorded root-rollback epoch using exact PK
// lookups.
func RelayCheckpointMetadataTx(ctx context.Context, tx db.Transaction, projectUID string) (db.RelayCheckpointMeta, error) {
	var meta db.RelayCheckpointMeta
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayResetMetadataPrefix+projectUID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return db.RelayCheckpointMeta{}, err
	}
	if err == nil {
		var cp db.RelayResetCheckpoint
		if json.Unmarshal([]byte(raw), &cp) == nil {
			meta.InstalledRootEpoch = cp.Manifest.ResetEpoch
			seen := map[db.RelayCheckpointEntity]struct{}{}
			addEntity := func(kind, entityUID string) {
				if kind == "" || entityUID == "" {
					return
				}
				ent := db.RelayCheckpointEntity{Kind: kind, EntityUID: entityUID}
				if _, ok := seen[ent]; !ok {
					seen[ent] = struct{}{}
					meta.InstalledEntities = append(meta.InstalledEntities, ent)
				}
			}
			var prov db.RootResetProvenance
			if json.Unmarshal(cp.Snapshot.Provenance, &prov) == nil {
				for _, ref := range prov.Entities {
					addEntity(ref.Kind, ref.EntityUID)
				}
				meta.InstalledReceiptUIDs = make([]string, 0, len(prov.Receipts))
				for _, receipt := range prov.Receipts {
					if receipt.EventUID != "" {
						meta.InstalledReceiptUIDs = append(meta.InstalledReceiptUIDs, receipt.EventUID)
					}
				}
			}
			var entities [][]byte
			if json.Unmarshal(cp.Snapshot.Entities, &entities) == nil {
				for _, rawEnt := range entities {
					if ev, dErr := db.DecodeRelaySourceEvent(rawEnt); dErr == nil && ev.IssueUID != nil && *ev.IssueUID != "" {
						addEntity("issue", *ev.IssueUID)
					}
				}
			}
			var events [][]byte
			if json.Unmarshal(cp.Snapshot.Events, &events) == nil {
				for _, rawEv := range events {
					if ev, dErr := db.DecodeRelaySourceEvent(rawEv); dErr == nil && ev.IssueUID != nil && *ev.IssueUID != "" {
						addEntity("issue", *ev.IssueUID)
					}
				}
			}
		}
	}
	var rawRollback string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.RelayRootRollbackKey(projectUID)).Scan(&rawRollback)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return meta, err
	}
	if err == nil {
		meta.RollbackRootEpoch, _ = strconv.ParseInt(rawRollback, 10, 64)
	}
	return meta, nil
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
		if accepted > 0 && (stream == db.RelayStreamEvent || stream == db.RelayStreamArtifact) {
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
	state.ArtifactEmitted, state.ArtifactAcknowledged, state.ArtifactAccepted, state.ArtifactHead, state.ArtifactHeadDigest, state.ArtifactAcceptedDigest, err = queryStream(db.RelayStreamArtifact)
	if err != nil {
		return db.RelayCursorState{}, fmt.Errorf("read relay artifact cursor state: %w", err)
	}
	var offeredSeq int64
	var offeredDigest string
	oErr := tx.QueryRowContext(ctx,
		`SELECT sequence, envelope_digest
		 FROM federation_relay_inbox
		 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3
		 ORDER BY sequence DESC LIMIT 1`,
		bindingUID, db.RelayStreamArtifact, epoch,
	).Scan(&offeredSeq, &offeredDigest)
	if oErr != nil && !errors.Is(oErr, sql.ErrNoRows) {
		return db.RelayCursorState{}, fmt.Errorf("read relay artifact inbox head: %w", oErr)
	}
	if oErr == nil {
		state.ArtifactOffered = offeredSeq
		state.ArtifactOfferedDigest = offeredDigest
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
// root hub. HasAnyHubRollback reports any hub rollback evidence (even when
// non-root edits or local blockers are also present), while HasRootOnlyRollback
// requires that every rolled-back item is root-authored and no local blocker
// would refuse InstallRelayReset.
func RelayRootRollbackStateTx(ctx context.Context, tx *sql.Tx, q db.RelayRootRollbackQuery, authorityUID string) (db.RelayRootRollbackInfo, error) {
	var info db.RelayRootRollbackInfo
	// Do not ask the hub to advance reset_epoch while earlier-epoch upstream
	// rows, active non-superseded downstream deliveries, or open claim requests
	// would block InstallRelayReset, but still inspect hub rollback evidence
	// for HasAnyHubRollback so an already-required reset drops rolled-back root
	// history instead of retaining it past the fresh checkpoint high-water mark.
	blocked, err := hasRelayResetRollbackBlockerTx(ctx, tx, q.ProjectID, q.ProjectUID, q.BindingUID, authorityUID, q.Epoch)
	if err != nil {
		return info, fmt.Errorf("check relay root rollback blockers: %w", err)
	}
	hasAny := false
	hasNonRoot := false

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
		hasAny = true
		if w.Receipt.IngressInstanceUID != w.Receipt.AuthorityUID {
			hasNonRoot = true
			continue
		}
		info.RootOnlyCount++
	}

	// 1b. Check displaced inbound events rewound by a hub sequence-replacement
	// conflict (for example after a lost ACK followed by replacement hub writes).
	evPrefix := db.RelayDisplacedEventMetadataPrefix + q.ProjectUID + "."
	eRows, err := tx.QueryContext(ctx,
		`SELECT value FROM meta WHERE key >= $1 AND key <= $2`,
		evPrefix+"0", evPrefix+"ZZZZZZZZZZZZZZZZZZZZZZZZZZ")
	if err != nil {
		return info, fmt.Errorf("read displaced relay events: %w", err)
	}
	var displacedEvents []db.DisplacedRelayEvent
	for eRows.Next() {
		var raw string
		if err := eRows.Scan(&raw); err != nil {
			_ = eRows.Close()
			return info, err
		}
		var w db.DisplacedRelayEvent
		if err := json.Unmarshal([]byte(raw), &w, json.RejectUnknownMembers(true)); err != nil {
			_ = eRows.Close()
			return info, err
		}
		displacedEvents = append(displacedEvents, w)
	}
	if err := eRows.Err(); err != nil {
		_ = eRows.Close()
		return info, err
	}
	if err := eRows.Close(); err != nil {
		return info, err
	}
	for _, w := range displacedEvents {
		// If the event was re-delivered at a new sequence in the current epoch,
		// it is no longer displaced.
		var reaccepted bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM federation_relay_inbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4)`,
			q.BindingUID, db.RelayStreamEvent, q.Epoch, w.EventUID).Scan(&reaccepted); err != nil {
			return info, err
		}
		if reaccepted {
			continue
		}
		var alive bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM events WHERE project_id=$1 AND uid=$2)`,
			q.ProjectID, w.EventUID).Scan(&alive); err != nil {
			return info, err
		}
		if !alive {
			continue
		}
		hasAny = true
		if w.OriginInstanceUID != authorityUID {
			hasNonRoot = true
			continue
		}
		info.RootOnlyCount++
	}

	// 2. Check excess accepted inbox rows past the restored hub's outbox heads
	// AND same-sequence replacement digests at the hub's current head.
	checkStream := func(stream string, hubHead int64, hubDigest string) (streamAny, streamNonRoot bool, rootCount int, err error) {
		if hubHead > 0 && hubDigest != "" {
			var localDigest, raw string
			err := tx.QueryRowContext(ctx,
				`SELECT envelope_digest, envelope FROM federation_relay_inbox
				 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence=$4`,
				q.BindingUID, stream, q.Epoch, hubHead,
			).Scan(&localDigest, &raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, false, 0, err
			}
			if err == nil && localDigest != hubDigest {
				streamAny = true
				var env db.RelayEnvelope
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					return false, false, 0, err
				}
				switch stream {
				case db.RelayStreamEvent:
					source, err := db.DecodeRelaySourceEvent(env.Body)
					if err != nil {
						return false, false, 0, err
					}
					if source.OriginInstanceUID != authorityUID {
						streamNonRoot = true
					} else {
						rootCount++
					}
				case db.RelayStreamReceipt:
					var receipt db.AttributionReceipt
					if err := json.Unmarshal(env.Body, &receipt); err != nil {
						return false, false, 0, err
					}
					if receipt.IngressInstanceUID != receipt.AuthorityUID {
						streamNonRoot = true
					} else {
						rootCount++
					}
				}
			}
		}

		rows, err := tx.QueryContext(ctx,
			`SELECT envelope FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4
			 ORDER BY sequence ASC`,
			q.BindingUID, stream, q.Epoch, hubHead,
		)
		if err != nil {
			return false, false, 0, err
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return false, false, 0, err
			}
			streamAny = true
			var env db.RelayEnvelope
			if err := json.Unmarshal([]byte(raw), &env); err != nil {
				_ = rows.Close()
				return false, false, 0, err
			}
			switch stream {
			case db.RelayStreamEvent:
				source, err := db.DecodeRelaySourceEvent(env.Body)
				if err != nil {
					_ = rows.Close()
					return false, false, 0, err
				}
				if source.OriginInstanceUID != authorityUID {
					streamNonRoot = true
				} else {
					rootCount++
				}
			case db.RelayStreamReceipt:
				var receipt db.AttributionReceipt
				if err := json.Unmarshal(env.Body, &receipt); err != nil {
					_ = rows.Close()
					return false, false, 0, err
				}
				if receipt.IngressInstanceUID != receipt.AuthorityUID {
					streamNonRoot = true
				} else {
					rootCount++
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, false, 0, err
		}
		if err := rows.Close(); err != nil {
			return false, false, 0, err
		}
		return streamAny, streamNonRoot, rootCount, nil
	}

	evAny, evNonRoot, excessEvents, err := checkStream(db.RelayStreamEvent, q.HubEventHead, q.HubEventDigest)
	if err != nil {
		return info, fmt.Errorf("inspect excess relay inbox events: %w", err)
	}
	hasAny = hasAny || evAny
	hasNonRoot = hasNonRoot || evNonRoot
	rcAny, rcNonRoot, excessReceipts, err := checkStream(db.RelayStreamReceipt, q.HubReceiptHead, q.HubReceiptDigest)
	if err != nil {
		return info, fmt.Errorf("inspect excess relay inbox receipts: %w", err)
	}
	hasAny = hasAny || rcAny
	hasNonRoot = hasNonRoot || rcNonRoot

	info.HasAnyHubRollback = hasAny
	info.RootOnlyCount += excessEvents + excessReceipts
	if !blocked && !hasNonRoot && info.RootOnlyCount > 0 {
		info.HasRootOnlyRollback = true
	} else {
		info.RootOnlyCount = 0
	}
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
	authorityUID := ""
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
			authorityUID = receipt.AuthorityUID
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
	blocked, err := hasRelayResetRollbackBlockerTx(ctx, tx, projectID, projectUID, bindingUID, authorityUID, epoch)
	if err != nil {
		return false, fmt.Errorf("check relay root rollback blockers: %w", err)
	}
	return !blocked, nil
}
