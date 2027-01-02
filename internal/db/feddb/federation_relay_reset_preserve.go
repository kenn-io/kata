package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// ClearDisplacedRelayReceipts removes witnesses when a replica leaves or a project retires.
func ClearDisplacedRelayReceipts(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectUID string) error {
	for _, base := range []string{db.DisplacedRelayReceiptPrefix, db.RelayDisplacedEventMetadataPrefix} {
		prefix := base + projectUID + "."
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key >= $1 AND key <= $2`, prefix+"0", prefix+"ZZZZZZZZZZZZZZZZZZZZZZZZZZ"); err != nil {
			return err
		}
	}
	return nil
}

// RelayIncomingConflict finds the first changed position in an accepted prefix,
// including previously accepted inbox rows skipped by a re-offered range after
// a lost acknowledgement and upstream restore.
func RelayIncomingConflict(ctx context.Context, tx *sql.Tx, bindingUID string, batch db.RelayBatch, epoch, through int64) (int64, error) {
	var first int64
	offered := make(map[int64]string, len(batch.Envelopes))
	var lastSeq int64
	for _, envelope := range batch.Envelopes {
		offered[envelope.Sequence] = envelope.Digest
		lastSeq = max(lastSeq, envelope.Sequence)
		var digest string
		err := tx.QueryRowContext(ctx, `SELECT envelope_digest FROM federation_relay_inbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence=$4`, bindingUID, batch.Stream, epoch, envelope.Sequence).Scan(&digest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if ((err == nil && digest != envelope.Digest) || (errors.Is(err, sql.ErrNoRows) && envelope.Sequence <= through)) && (first == 0 || envelope.Sequence < first) {
			first = envelope.Sequence
		}
		var sequence int64
		err = tx.QueryRowContext(ctx, `SELECT sequence FROM federation_relay_inbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4 AND sequence<>$5`, bindingUID, batch.Stream, epoch, envelope.SourceUID, envelope.Sequence).Scan(&sequence)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil && (first == 0 || min(sequence, envelope.Sequence) < first) {
			first = min(sequence, envelope.Sequence)
		}
	}
	if len(batch.Envelopes) > 0 && lastSeq > batch.After && (batch.After > 0 || batch.AfterAuthoritative) {
		rows, err := tx.QueryContext(ctx,
			`SELECT sequence, envelope_digest FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4 AND sequence<=$5
			 ORDER BY sequence ASC`,
			bindingUID, batch.Stream, epoch, batch.After, lastSeq)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var seq int64
			var digest string
			if err := rows.Scan(&seq, &digest); err != nil {
				_ = rows.Close()
				return 0, err
			}
			if offeredDigest, ok := offered[seq]; !ok || offeredDigest != digest {
				if first == 0 || seq < first {
					first = seq
				}
				break
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
	}
	return first, nil
}

// RewindRelayIncoming clears the changed suffix and rewinds its cursor,
// recording displaced event witnesses for previously accepted event envelopes
// strictly above batch.After whose source UID is absent from batch so a hub
// backup restore after a lost ACK cannot hide rolled-back events without
// flagging valid already-acknowledged events rewound only because an earlier
// author event moved to a higher sequence.
func RewindRelayIncoming(ctx context.Context, tx *sql.Tx, bindingUID, stream string, epoch, from int64, batch db.RelayBatch) (int64, error) {
	if stream == db.RelayStreamEvent && (batch.After > 0 || batch.AfterAuthoritative) {
		inBatch := make(map[string]struct{}, len(batch.Envelopes))
		for _, env := range batch.Envelopes {
			inBatch[env.SourceUID] = struct{}{}
		}
		minSeq := max(from, batch.After+1)
		rows, err := tx.QueryContext(ctx,
			`SELECT project_uid, source_uid, envelope FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>=$4`,
			bindingUID, stream, epoch, minSeq)
		if err != nil {
			return 0, err
		}
		var displaced []db.DisplacedRelayEvent
		for rows.Next() {
			var projectUID, sourceUID, raw string
			if err := rows.Scan(&projectUID, &sourceUID, &raw); err != nil {
				_ = rows.Close()
				return 0, err
			}
			if _, present := inBatch[sourceUID]; present {
				continue
			}
			var env db.RelayEnvelope
			if json.Unmarshal([]byte(raw), &env) != nil {
				continue
			}
			source, err := db.DecodeRelaySourceEvent(env.Body)
			if err != nil || source.EventUID == "" {
				continue
			}
			displaced = append(displaced, db.DisplacedRelayEvent{
				ProjectUID:        projectUID,
				EventUID:          source.EventUID,
				OriginInstanceUID: source.OriginInstanceUID,
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		for _, witness := range displaced {
			raw, err := json.Marshal(witness)
			if err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`,
				db.RelayDisplacedEventKey(witness.ProjectUID, witness.EventUID), string(raw)); err != nil {
				return 0, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM federation_relay_inbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>=$4`, bindingUID, stream, epoch, from); err != nil {
		return 0, err
	}
	var offeredThrough int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(sequence),0)
		 FROM federation_relay_inbox
		 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`,
		bindingUID, stream, epoch,
	).Scan(&offeredThrough); err != nil {
		return 0, err
	}
	var firstUnresolved sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MIN(sequence)
		 FROM federation_relay_inbox
		 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND accepted=0`,
		bindingUID, stream, epoch,
	).Scan(&firstUnresolved); err != nil {
		return 0, err
	}
	var acceptedThrough int64
	if firstUnresolved.Valid {
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(sequence),0)
			 FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND accepted=1 AND sequence<$4`,
			bindingUID, stream, epoch, firstUnresolved.Int64,
		).Scan(&acceptedThrough); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(sequence),0)
			 FROM federation_relay_inbox
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND accepted=1`,
			bindingUID, stream, epoch,
		).Scan(&acceptedThrough); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_cursors SET offered_through=$1,accepted_through=$2 WHERE binding_uid=$3 AND stream=$4 AND reset_epoch=$5`, offeredThrough, acceptedThrough, bindingUID, stream, epoch); err != nil {
		return 0, err
	}
	return acceptedThrough, nil
}

// ResolveSkippedRelayArtifactMisses retires earlier staged artifact offers
// strictly below batchStart. Both push and pull senders always transmit from
// their lowest unacknowledged outbox row in ascending sequence order, so any
// staged inbox row below batchStart has already been pruned or skipped on the
// sender and will never be re-sent. It returns true if any unresolved offer
// remains in (afterSeq, beforeSeq).
func ResolveSkippedRelayArtifactMisses(ctx context.Context, tx *sql.Tx, bindingUID string, epoch, afterSeq, beforeSeq, batchStart int64) (bool, error) {
	if batchStart > afterSeq+1 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE federation_relay_inbox SET accepted=1
			 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4 AND sequence<$5 AND accepted=0`,
			bindingUID, db.RelayStreamArtifact, epoch, afterSeq, min(beforeSeq, batchStart),
		); err != nil {
			return false, err
		}
	}
	var remaining bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM federation_relay_inbox
			WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND sequence>$4 AND sequence<$5 AND accepted=0
		)`,
		bindingUID, db.RelayStreamArtifact, epoch, afterSeq, beforeSeq,
	).Scan(&remaining)
	return remaining, err
}

// DisplacedRelayReceiptAlive checks the event and the entity it created.
func DisplacedRelayReceiptAlive(ctx context.Context, tx db.Transaction, witness db.DisplacedRelayReceipt) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN projects p ON p.id=e.project_id WHERE p.uid=$1 AND e.uid=$2) OR EXISTS(SELECT 1 FROM issues i JOIN projects p ON p.id=i.project_id WHERE p.uid=$1 AND $3='issue' AND i.uid=$4) OR EXISTS(SELECT 1 FROM comments c JOIN issues i ON i.id=c.issue_id JOIN projects p ON p.id=i.project_id WHERE p.uid=$1 AND $3='comment' AND c.uid=$4)`, witness.Receipt.ProjectUID, witness.Receipt.EventUID, witness.Kind, witness.EntityUID).Scan(&exists)
	return exists, err
}

// RelayReceiptCreationRefs recovers existing creation links for the same signed event.
func RelayReceiptCreationRefs(ctx context.Context, tx *sql.Tx, receipt db.AttributionReceipt) ([]db.EntityProvenance, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.kind,e.entity_uid FROM federation_entity_provenance e JOIN federation_event_provenance p ON p.project_uid=e.project_uid AND p.event_uid=e.event_uid WHERE p.project_uid=$1 AND p.event_uid=$2 AND p.content_hash=$3`, receipt.ProjectUID, receipt.EventUID, receipt.ContentHash)
	if err != nil {
		return nil, err
	}
	var refs []db.EntityProvenance
	for rows.Next() {
		ref := db.EntityProvenance{ProjectUID: receipt.ProjectUID, EventUID: receipt.EventUID}
		if err := rows.Scan(&ref.Kind, &ref.EntityUID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.DisplacedRelayReceiptKey(receipt.ProjectUID, receipt.EventUID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return refs, nil
	}
	if err != nil {
		return nil, err
	}
	var witness db.DisplacedRelayReceipt
	if err := json.Unmarshal([]byte(raw), &witness); err != nil {
		return nil, err
	}
	if witness.Receipt.ProjectUID == receipt.ProjectUID && witness.Receipt.EventUID == receipt.EventUID && witness.Receipt.ContentHash == receipt.ContentHash && witness.Kind != "" && witness.EntityUID != "" {
		refs = append(refs, db.EntityProvenance{ProjectUID: receipt.ProjectUID, EventUID: receipt.EventUID, Kind: witness.Kind, EntityUID: witness.EntityUID})
	}
	return refs, nil
}

// ReplaceRelayReceipts records displaced evidence before removing conflicting receipts.
func ReplaceRelayReceipts(ctx context.Context, tx *sql.Tx, receipt db.AttributionReceipt) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT event_uid,receipt FROM federation_event_provenance WHERE project_uid=$1 AND (event_uid=$2 OR (reset_epoch=$3 AND sequence=$4))`, receipt.ProjectUID, receipt.EventUID, receipt.ResetEpoch, receipt.Sequence)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var removed []db.DisplacedRelayReceipt
	for rows.Next() {
		var eventUID, raw string
		if err := rows.Scan(&eventUID, &raw); err != nil {
			return false, err
		}
		var old db.AttributionReceipt
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return false, err
		}
		oldJSON, err := json.Marshal(old)
		if err != nil {
			return false, err
		}
		incoming, err := json.Marshal(receipt)
		if err != nil {
			return false, err
		}
		if string(oldJSON) != string(incoming) {
			removed = append(removed, db.DisplacedRelayReceipt{Receipt: old})
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, witness := range removed {
		if witness.Receipt.EventUID != receipt.EventUID {
			err := tx.QueryRowContext(ctx, `SELECT kind,entity_uid FROM federation_entity_provenance WHERE project_uid=$1 AND event_uid=$2`, receipt.ProjectUID, witness.Receipt.EventUID).Scan(&witness.Kind, &witness.EntityUID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
			alive, err := DisplacedRelayReceiptAlive(ctx, tx, witness)
			if err != nil {
				return false, err
			}
			if alive {
				raw, err := json.Marshal(witness)
				if err != nil {
					return false, err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO NOTHING`, db.DisplacedRelayReceiptKey(receipt.ProjectUID, witness.Receipt.EventUID), string(raw)); err != nil {
					return false, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2`, receipt.ProjectUID, witness.Receipt.EventUID); err != nil {
			return false, err
		}
	}
	return len(removed) > 0, nil
}

// RelayRetainedReceiptRow is one stored root receipt joined to the event row
// it attests, as the backend loads it: the raw receipt plus the columns the
// store indexed from it.
type RelayRetainedReceiptRow struct {
	EventID     int64
	Receipt     string
	ContentHash string
	ResetEpoch  int64
	Sequence    int64
	KeyID       string
}

// RelayPostCheckpointCandidate is a retained root receipt newer than the
// checkpoint being installed (or a replayable sibling receipt preserved across
// an explicit root-rollback reconciliation) and the stored event it attests.
type RelayPostCheckpointCandidate struct {
	EventID                  int64
	Receipt                  db.AttributionReceipt
	RollbackPreservedSibling bool
}

// RelayPostCheckpointHighWater returns the greatest receipt position in a
// checkpoint's provenance. Root reset provenance contains every receipt known
// at capture, so that position is the checkpoint's project-wide high-water
// mark.
func RelayPostCheckpointHighWater(receipts []db.AttributionReceipt) (int64, int64) {
	var epoch, sequence int64
	for _, receipt := range receipts {
		if receipt.ResetEpoch > epoch || (receipt.ResetEpoch == epoch && receipt.Sequence > sequence) {
			epoch, sequence = receipt.ResetEpoch, receipt.Sequence
		}
	}
	return epoch, sequence
}

// RelayPostCheckpointCandidates decodes retained receipt rows and keeps the
// ones a checkpoint install must replay: receipts past the checkpoint's
// high-water mark (epoch, sequence) for events the checkpoint does not
// already carry in known. A row whose indexed columns disagree with its
// stored receipt is corrupt and fails with ErrFederationIngestValidation.
func RelayPostCheckpointCandidates(rows []RelayRetainedReceiptRow, projectUID string, known map[string]struct{}, epoch, sequence int64) ([]RelayPostCheckpointCandidate, error) {
	return RelayPostCheckpointCandidatesWithRollback(rows, projectUID, known, epoch, sequence, false)
}

// RelayPostCheckpointCandidatesWithRollback is RelayPostCheckpointCandidates
// with an explicit flag indicating a root backup rollback reconciliation.
// Omitted root-authored receipts at or below the checkpoint high-water mark
// (epoch, sequence) were already sealed or purged by the root and are dropped;
// omitted root-authored receipts strictly past (epoch, sequence) are retained
// on ordinary forwarded checkpoints so legitimate post-capture root edits are
// never discarded, and dropped only during an explicit root-rollback install.
// Omitted sibling-authored receipts at or below (epoch, sequence) whose source
// event row is still locally intact are preserved during an explicit
// root-rollback install (with their displaced witness kept until the sibling
// author reconnects) so an offline sibling cannot halt recovery across a
// restored pre-purge backup; missing source rows still block installation.
func RelayPostCheckpointCandidatesWithRollback(rows []RelayRetainedReceiptRow, projectUID string, known map[string]struct{}, epoch, sequence int64, rootRollback bool) ([]RelayPostCheckpointCandidate, error) {
	var candidates []RelayPostCheckpointCandidate
	omitted := 0
	for _, row := range rows {
		var receipt db.AttributionReceipt
		if err := json.Unmarshal([]byte(row.Receipt), &receipt, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		if receipt.ProjectUID != projectUID || receipt.ContentHash != row.ContentHash || receipt.ResetEpoch != row.ResetEpoch || receipt.Sequence != row.Sequence || receipt.KeyID != row.KeyID {
			return nil, fmt.Errorf("%w: retained root receipt metadata differs", db.ErrFederationIngestValidation)
		}
		if _, exists := known[receipt.EventUID]; exists {
			continue
		}
		if receipt.IngressInstanceUID == receipt.AuthorityUID && (rootRollback || row.EventID == 0 || receipt.ResetEpoch < epoch || (receipt.ResetEpoch == epoch && receipt.Sequence <= sequence)) {
			// Root-authored events omitted from a root checkpoint whose
			// high-water mark already passed them (or during an explicit
			// root rollback reconciliation) have no author relay to resend
			// them.
			continue
		}
		if row.EventID == 0 {
			omitted++
			continue
		}
		if receipt.ResetEpoch < epoch || (receipt.ResetEpoch == epoch && receipt.Sequence <= sequence) {
			if rootRollback {
				candidates = append(candidates, RelayPostCheckpointCandidate{
					EventID:                  row.EventID,
					Receipt:                  receipt,
					RollbackPreservedSibling: true,
				})
				continue
			}
			omitted++
			continue
		}
		candidates = append(candidates, RelayPostCheckpointCandidate{EventID: row.EventID, Receipt: receipt})
	}
	if omitted > 0 {
		return nil, fmt.Errorf("%w: checkpoint omitted retained receipt history for %d events; recovery waits until the author relay syncs its next new edit; then retry with a fresh root checkpoint", db.ErrFederationResetBlockedByPendingPush, omitted)
	}
	return candidates, nil
}

// RetainPostCheckpointEvents keeps root-accepted events that arrived after
// the signed checkpoint was captured, as well as replayable sibling-authored
// edits preserved across an explicit root-rollback install. They are replayed
// after its exact snapshot so installing an older forwarded checkpoint cannot
// erase accepted local intent and an offline sibling cannot halt pre-purge
// restore recovery. The events, receipts, keys and creation references they
// need are appended to events and provenance; displaced witnesses that must
// remain persisted until the sibling author reconnects are returned.
func (p RelayResetProtocol) RetainPostCheckpointEvents(ctx context.Context, projectID int64, projectUID string, checkpointPin db.RootKeyPin, events []db.RemoteEvent, provenance *db.RootResetProvenance, rootRollback bool) ([]db.RemoteEvent, []db.DisplacedRelayReceipt, error) {
	knownEvents := make(map[string]struct{}, len(events))
	knownIssues := make(map[string]struct{}, len(events))
	for _, event := range events {
		knownEvents[event.EventUID] = struct{}{}
		if issueUID, err := db.RemoteEventIssueUID(event); err == nil && issueUID != "" {
			knownIssues[issueUID] = struct{}{}
		}
	}
	knownReceipts := make(map[string]struct{}, len(provenance.Receipts))
	knownPositions := make(map[[2]int64]struct{}, len(provenance.Receipts))
	for _, receipt := range provenance.Receipts {
		knownReceipts[receipt.EventUID] = struct{}{}
		knownPositions[[2]int64{receipt.ResetEpoch, receipt.Sequence}] = struct{}{}
	}
	knownKeys := make(map[string]struct{}, len(provenance.Keys))
	for _, key := range provenance.Keys {
		knownKeys[key.KeyID] = struct{}{}
	}
	knownEntities := make(map[string]struct{}, len(provenance.Entities))
	for _, ref := range provenance.Entities {
		knownEntities[ref.Kind+"/"+ref.EntityUID] = struct{}{}
	}
	checkpointEpoch, checkpointSequence := RelayPostCheckpointHighWater(provenance.Receipts)
	rows, err := p.Backend.RelayPostCheckpointReceipts(ctx, projectID, projectUID, checkpointEpoch, checkpointSequence)
	if err != nil {
		return nil, nil, err
	}
	candidates, err := RelayPostCheckpointCandidatesWithRollback(rows, projectUID, knownReceipts, checkpointEpoch, checkpointSequence, rootRollback)
	if err != nil {
		return nil, nil, err
	}
	for _, candidate := range candidates {
		knownReceipts[candidate.Receipt.EventUID] = struct{}{}
	}
	witnesses, err := p.Backend.MetaValuesWithPrefix(ctx, db.DisplacedRelayReceiptPrefix+projectUID+".")
	if err != nil {
		return nil, nil, err
	}
	for _, raw := range witnesses {
		var witness db.DisplacedRelayReceipt
		if err := json.Unmarshal([]byte(raw), &witness, json.RejectUnknownMembers(true)); err != nil {
			return nil, nil, fmt.Errorf("invalid displaced receipt: %w", err)
		}
		receipt := witness.Receipt
		if receipt.ProjectUID != projectUID {
			return nil, nil, fmt.Errorf("%w: displaced receipt changes project", db.ErrFederationIngestValidation)
		}
		key, err := p.Backend.RootPin(ctx, projectUID, receipt.KeyID)
		if err != nil {
			return nil, nil, err
		}
		if key.AuthorityUID != checkpointPin.AuthorityUID {
			return nil, nil, errors.New("displaced receipt changes checkpoint authority")
		}
		if err := db.VerifyRootReceipt(key, receipt); err != nil {
			return nil, nil, err
		}
		if _, covered := knownReceipts[receipt.EventUID]; covered {
			continue
		}
		// A displaced receipt authored directly on the root hub cannot be
		// resent by any author relay; installing a fresh root checkpoint
		// reconciles the spoke back to the restored root state.
		if receipt.IngressInstanceUID == receipt.AuthorityUID {
			continue
		}
		if rootRollback {
			stored, found, err := p.Backend.StoredEventByUID(ctx, projectID, receipt.EventUID)
			if err != nil {
				return nil, nil, err
			}
			if found {
				candidates = append(candidates, RelayPostCheckpointCandidate{
					EventID:                  stored.ID,
					Receipt:                  receipt,
					RollbackPreservedSibling: true,
				})
				knownReceipts[receipt.EventUID] = struct{}{}
				continue
			}
		}
		alive, err := p.Backend.DisplacedRelayReceiptAlive(ctx, witness)
		if err != nil {
			return nil, nil, err
		}
		if alive {
			return nil, nil, fmt.Errorf("%w: checkpoint omitted displaced receipt history; recovery waits until the author relay syncs its next new edit; then retry with a fresh root checkpoint", db.ErrFederationResetBlockedByPendingPush)
		}
	}
	var retainedWitnesses []db.DisplacedRelayReceipt
	for _, candidate := range candidates {
		receipt := candidate.Receipt
		rootKey, err := p.Backend.RootPin(ctx, projectUID, receipt.KeyID)
		if err != nil {
			return nil, nil, err
		}
		if rootKey.AuthorityUID != checkpointPin.AuthorityUID {
			return nil, nil, errors.New("retained root receipt changes checkpoint authority")
		}
		if err := db.VerifyRootReceipt(rootKey, receipt); err != nil {
			return nil, nil, err
		}
		stored, err := p.Backend.StoredEvent(ctx, candidate.EventID)
		if err != nil {
			return nil, nil, err
		}
		source := db.RemoteEventFromStored(stored)
		if source.ProjectUID != projectUID || source.EventUID != receipt.EventUID || source.ContentHash != receipt.ContentHash || source.Actor != receipt.SourceActor {
			return nil, nil, db.ErrRemoteEventHashMismatch
		}
		if _, err := db.EncodeRelaySourceEvent(source); err != nil {
			return nil, nil, err
		}
		handle, refs, err := db.EventCreationProvenance(source)
		if err != nil {
			return nil, nil, err
		}
		if handle != receipt.Teammate {
			return nil, nil, db.ErrRemoteEventHashMismatch
		}
		issueUID, issueErr := db.RemoteEventIssueUID(source)
		if candidate.RollbackPreservedSibling && issueErr == nil && issueUID != "" &&
			source.Type != "issue.created" && source.Type != "issue.snapshot" {
			if _, ok := knownIssues[issueUID]; !ok {
				// Subject issue was a rolled-back root-authored issue dropped
				// by the restore; do not replay an orphan mutation onto a
				// projection that no longer has that issue.
				continue
			}
		}
		if issueErr == nil && issueUID != "" && (source.Type == "issue.created" || source.Type == "issue.snapshot") {
			knownIssues[issueUID] = struct{}{}
		}
		if _, exists := knownEvents[source.EventUID]; !exists {
			events = append(events, source)
			knownEvents[source.EventUID] = struct{}{}
		}
		if _, exists := knownKeys[rootKey.KeyID]; !exists {
			rootKey.Retired = true
			provenance.Keys = append(provenance.Keys, rootKey)
			knownKeys[rootKey.KeyID] = struct{}{}
		}
		pos := [2]int64{receipt.ResetEpoch, receipt.Sequence}
		if _, collision := knownPositions[pos]; !collision || !candidate.RollbackPreservedSibling {
			provenance.Receipts = append(provenance.Receipts, receipt)
			knownReceipts[receipt.EventUID] = struct{}{}
			knownPositions[pos] = struct{}{}
			for _, ref := range refs {
				identity := ref.Kind + "/" + ref.EntityUID
				if _, exists := knownEntities[identity]; exists {
					continue
				}
				provenance.Entities = append(provenance.Entities, ref)
				knownEntities[identity] = struct{}{}
			}
		}
		if candidate.RollbackPreservedSibling {
			witness := db.DisplacedRelayReceipt{Receipt: receipt}
			if len(refs) > 0 {
				witness.Kind = refs[0].Kind
				witness.EntityUID = refs[0].EntityUID
			}
			retainedWitnesses = append(retainedWitnesses, witness)
		}
	}
	return events, retainedWitnesses, nil
}
