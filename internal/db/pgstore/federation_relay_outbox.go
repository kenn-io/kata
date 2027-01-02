package pgstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
)

// RelayAcknowledgedThrough reads the sender's durable prefix.
func (d *Store) RelayAcknowledgedThrough(ctx context.Context, bindingUID string, epoch int64, stream string) (int64, error) {
	var through int64
	err := d.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3`, bindingUID, stream, epoch).Scan(&through)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return through, err
}

// RewindRelayDeliveries reopens the suffix lost by the upstream.
func (d *Store) RewindRelayDeliveries(ctx context.Context, bindingUID string, epoch int64, through int64) (int, error) {
	ctx = db.WithRelayRequestedEpoch(ctx, epoch)
	stream := db.RelayStreamEvent
	var count int
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		grant, err := d.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		if grant.ID != 0 || (grant.RelayResetEpoch != epoch && !feddb.RelayUpstreamEarlierEpoch(grant, stream, epoch)) || epoch <= 0 || through < 0 {
			return db.ErrFederationIngestValidation
		}
		var acknowledged int64
		err = tx.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 FOR UPDATE`, bindingUID, stream, epoch).Scan(&acknowledged)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if through >= acknowledged {
			return nil
		}
		count, err = d.relayReset(tx).ReopenRelayEvents(ctx, tx, *grant.ProjectID, bindingUID, epoch, through)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE federation_relay_cursors SET acknowledged_through=$1,emitted_through=$2 WHERE binding_uid=$3 AND stream=$4 AND reset_epoch=$5`, through, through, bindingUID, stream, epoch)
		return err
	})
	return count, err
}

// RewindRelayArtifactDeliveries reopens acknowledged artifact offers lost by a
// restored upstream hub while keeping emitted_through intact so an interrupted
// re-upload does not falsely look like a spoke restore against staged manifests.
func (d *Store) RewindRelayArtifactDeliveries(ctx context.Context, bindingUID string, epoch int64, through int64) (int, error) {
	ctx = db.WithRelayRequestedEpoch(ctx, epoch)
	stream := db.RelayStreamArtifact
	var count int
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		grant, err := d.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		if grant.ID != 0 || (grant.RelayResetEpoch != epoch && !feddb.RelayUpstreamEarlierEpoch(grant, stream, epoch)) || epoch <= 0 || through < 0 {
			return db.ErrFederationIngestValidation
		}
		var acknowledged int64
		err = tx.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 FOR UPDATE`, bindingUID, stream, epoch).Scan(&acknowledged)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if through >= acknowledged {
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox
			SET acknowledged=0
			WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND acknowledged=1
			  AND EXISTS(
				SELECT 1
				FROM federation_embedding_artifacts a
				JOIN issues i ON i.uid=a.issue_uid AND i.project_id=$5
				WHERE a.project_uid=federation_relay_outbox.project_uid
				  AND a.digest=federation_relay_outbox.source_hash
				  AND a.staging_expires_at IS NULL
				  AND i.deleted_at IS NULL
			  )`, bindingUID, stream, epoch, through, *grant.ProjectID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		count = int(n)
		_, err = tx.ExecContext(ctx, `UPDATE federation_relay_cursors SET acknowledged_through=$1 WHERE binding_uid=$2 AND stream=$3 AND reset_epoch=$4`, through, bindingUID, stream, epoch)
		return err
	})
	return count, err
}

// PendingRelayDeliveries durably marks the selected prefix emitted before the
// caller can send it. Lost responses replay its retained bytes and identities.
func (d *Store) PendingRelayDeliveries(ctx context.Context, bindingUID, stream string, limit int) ([]db.RelayEnvelope, error) {
	if limit <= 0 || limit > 1024 || (stream != db.RelayStreamEvent && stream != db.RelayStreamReceipt && stream != db.RelayStreamArtifact) {
		return nil, fmt.Errorf("%w: invalid relay batch limit or stream", db.ErrFederationIngestValidation)
	}
	if stream == db.RelayStreamArtifact {
		limit = min(limit, 32)
	}
	output := []db.RelayEnvelope{}
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		output = []db.RelayEnvelope{}
		grant, err := d.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		requested := feddb.RelayRequestedEpoch(ctx)
		if feddb.RelayUpstreamEarlierEpoch(grant, stream, requested) {
			grant.RelayResetEpoch = requested
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, *grant.ProjectID).Scan(&projectUID); err != nil {
			return err
		}
		if err := db.RequireProjectEventFeatures(ctx, tx, projectUID, true); err != nil {
			return err
		}
		// Event and artifact rows a forwarded root reset superseded stay as
		// history and are not offered again; the checkpoint carries their state.
		superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		// Lock the stream cursor before touching outbox rows, the same order an
		// acknowledgement uses, so a replay poll and an ack never wait on each other.
		var emittedThrough int64
		if err := tx.QueryRowContext(ctx, `SELECT emitted_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 FOR UPDATE`, bindingUID, stream, grant.RelayResetEpoch).Scan(&emittedThrough); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var heldUIDs map[string]bool
		if stream == db.RelayStreamEvent && db.RelaySkipActiveHolds(ctx) {
			heldUIDs, err = feddb.HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
			if err != nil {
				return err
			}
		}
		queryLimit := limit + len(heldUIDs)
		rows, err := tx.QueryContext(ctx, `SELECT id,source_uid,envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 AND id>$4 ORDER BY id LIMIT $5`, bindingUID, stream, grant.RelayResetEpoch, superseded.BoundaryFor(stream, grant.RelayResetEpoch, grant.RelayResetEpoch), queryLimit)
		if err != nil {
			return err
		}
		var ids []int64
		total := 0
		manifestLimit := db.MaxRelayEnvelopeBytes
		if stream == db.RelayStreamArtifact {
			manifestLimit = 2 << 20
		}
		var declaredBytes int64
		for rows.Next() {
			var id int64
			var sourceUID, raw string
			if err = rows.Scan(&id, &sourceUID, &raw); err != nil {
				break
			}
			if heldUIDs[sourceUID] {
				continue
			}
			if len(output) >= limit {
				break
			}
			var e db.RelayEnvelope
			if err = json.Unmarshal([]byte(raw), &e); err != nil {
				break
			}
			if err = feddb.RequireRelayEnvelopeFeatures(ctx, e); err != nil {
				break
			}
			if total+len(e.Body) > manifestLimit {
				break
			}
			if stream == db.RelayStreamArtifact {
				var manifest embedding.ArtifactManifest
				if json.Unmarshal(e.Body, &manifest, json.RejectUnknownMembers(true)) != nil || embedding.ValidateArtifactManifest(manifest) != nil || !db.ValidRelayArtifactSourceUID(e.SourceUID, manifest.Digest) || manifest.Digest != e.SourceHash || manifest.ProjectUID != e.ProjectUID {
					err = db.ErrFederationIngestValidation
					break
				}
				if manifest.VectorByteSize > embedding.MaxArtifactBatchBytes-declaredBytes {
					break
				}
				declaredBytes += manifest.VectorByteSize
			}
			total += len(e.Body)
			output = append(output, e)
			ids = append(ids, id)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		if stream == db.RelayStreamEvent {
			events, err := db.RelayEventFeaturePrefix(ctx, relayResetBackend{tx: tx}, projectUID, output)
			if err != nil {
				return err
			}
			output, ids = output[:len(events)], ids[:len(events)]
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET emitted=1 WHERE id=$1`, id); err != nil {
				return err
			}
		}
		if len(ids) > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO federation_relay_cursors(project_uid,binding_uid,stream,reset_epoch,emitted_through) VALUES($1,$2,$3,$4,$5) ON CONFLICT(binding_uid,stream,reset_epoch) DO UPDATE SET emitted_through=GREATEST(federation_relay_cursors.emitted_through,excluded.emitted_through)`, projectUID, bindingUID, stream, grant.RelayResetEpoch, ids[len(ids)-1]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return output, nil
}

// AckRelayDeliveries accepts only the exact digest of an emitted endpoint and
// refuses to skip any earlier un-emitted row. Sequence gaps from other streams
// are legal; arithmetic contiguity is never assumed. Rows at or below the
// binding's acknowledged cursor were settled by an earlier acknowledgement, so
// only the interval above that cursor is checked and updated.
func (d *Store) AckRelayDeliveries(ctx context.Context, bindingUID string, epoch int64, stream string, through int64, digest string) error {
	ctx = db.WithRelayRequestedEpoch(ctx, epoch)
	return d.relayTx(ctx, func(tx *sql.Tx) error {
		grant, err := d.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		previousEpoch := feddb.RelayUpstreamEarlierEpoch(grant, stream, epoch)
		if (epoch != grant.RelayResetEpoch && !previousEpoch) || through <= 0 {
			return fmt.Errorf("%w: invalid relay ack epoch or endpoint", db.ErrFederationIngestValidation)
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, *grant.ProjectID).Scan(&projectUID); err != nil {
			return err
		}
		// Superseded rows were never offered, so they neither break the emitted
		// prefix nor receive an acknowledgement the peer never gave.
		superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(stream, epoch, epoch)
		var raw string
		var emitted int
		if err := tx.QueryRowContext(ctx, `SELECT envelope,emitted FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id=$4`, bindingUID, stream, epoch, through).Scan(&raw, &emitted); err != nil {
			return err
		}
		var e db.RelayEnvelope
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			return err
		}
		if emitted != 1 || e.Digest != digest {
			return fmt.Errorf("%w: relay ack does not identify an emitted envelope", db.ErrFederationIngestValidation)
		}
		var acknowledgedThrough int64
		if err := tx.QueryRowContext(ctx, `SELECT acknowledged_through FROM federation_relay_cursors WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 FOR UPDATE`, bindingUID, stream, epoch).Scan(&acknowledgedThrough); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if through <= acknowledgedThrough {
			return nil
		}
		// Rows at or below the acknowledged cursor were settled earlier, and rows
		// at or below the superseded boundary were never offered in this epoch.
		settled := max(acknowledgedThrough, boundary)
		var heldUIDs map[string]bool
		if stream == db.RelayStreamEvent {
			heldUIDs, err = feddb.HeldRelaySourceUIDsTx(ctx, tx, bindingUID)
			if err != nil {
				return err
			}
		}
		if len(heldUIDs) == 0 {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND id<=$5 AND acknowledged=0 AND emitted=0`, bindingUID, stream, epoch, settled, through).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return fmt.Errorf("%w: relay ack skips an un-emitted delivery", db.ErrFederationIngestValidation)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET acknowledged=1 WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND id<=$5 AND acknowledged=0 AND (id>$6 OR emitted=1)`, bindingUID, stream, epoch, acknowledgedThrough, through, boundary); err != nil {
				return err
			}
		} else {
			if heldUIDs[e.SourceUID] {
				return fmt.Errorf("%w: relay ack targets a held delivery", db.ErrFederationIngestValidation)
			}
			rows, err := tx.QueryContext(ctx, `SELECT id,source_uid,emitted FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND id>$4 AND id<=$5 AND acknowledged=0`, bindingUID, stream, epoch, acknowledgedThrough, through)
			if err != nil {
				return err
			}
			var ackIDs []int64
			for rows.Next() {
				var rowID int64
				var sourceUID string
				var rowEmitted int
				if err := rows.Scan(&rowID, &sourceUID, &rowEmitted); err != nil {
					_ = rows.Close()
					return err
				}
				if heldUIDs[sourceUID] {
					continue
				}
				if rowID > settled && rowEmitted == 0 {
					_ = rows.Close()
					return fmt.Errorf("%w: relay ack skips an un-emitted delivery", db.ErrFederationIngestValidation)
				}
				if rowID > boundary || rowEmitted == 1 {
					ackIDs = append(ackIDs, rowID)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for _, rowID := range ackIDs {
				if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET acknowledged=1 WHERE id=$1`, rowID); err != nil {
					return err
				}
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE federation_relay_cursors SET acknowledged_through=$1 WHERE binding_uid=$2 AND stream=$3 AND reset_epoch=$4`, through, bindingUID, stream, epoch)
		return err
	})
}

func (d *Store) relayGrantTx(ctx context.Context, tx *sql.Tx, bindingUID, capability string) (db.FederationEnrollment, error) {
	if err := lockProjectAccess(ctx, tx); err != nil {
		return db.FederationEnrollment{}, err
	}
	// Discovery before the binding lock is not admission; the fence rechecks the
	// exact grant under the binding-first lock order before any data is exposed.
	grant, err := scanFederationEnrollment(tx.QueryRowContext(ctx, federationEnrollmentSelect+` WHERE relay_binding_uid=$1`, bindingUID))
	if errors.Is(err, db.ErrNotFound) {
		return d.upstreamRelayGrantTx(ctx, tx, bindingUID)
	}
	if err != nil {
		return grant, err
	}
	if grant.ProjectID == nil || grant.RelayProtocolVersion != db.RelayProtocolVersion {
		return grant, db.ErrNotFound
	}
	if err = d.FederationEnrollmentTransactionFence(grant, *grant.ProjectID, capability)(ctx, tx); err != nil {
		return db.FederationEnrollment{}, err
	}
	return d.activateRelayCheckpointTx(ctx, tx, grant)
}

// queueRelaySourceTx is called by the shared source-event insertion path, in
// the transaction which owns both the event and its projected mutation.
func (d *Store) queueRelaySourceTx(ctx context.Context, tx *sql.Tx, event db.Event) error {
	// Local catalog, transport and claim audits are not shared content.
	// Unknown data events still retain delivery intent for quarantine handling.
	if db.RelayEventIsLocalAudit(event.Type) {
		return nil
	}
	if err := d.retainPendingCreationTx(ctx, tx, event); err != nil {
		return err
	}
	body, err := db.EncodeRelaySourceEvent(db.RemoteEventFromStored(event))
	if err != nil {
		return err
	}
	if err := queueRelayBodyTx(ctx, tx, event.ProjectID, event.ProjectUID, db.RelayStreamEvent, event.UID, event.ContentHash, body, d.instanceUID); err != nil {
		return err
	}
	if event.Type == "issue.restored" && event.IssueUID != nil {
		return d.queueRestoredArtifactsTx(ctx, tx, event)
	}
	return nil
}

// artifactReoffer is a locally queued artifact that a peer may have pruned.
type artifactReoffer struct {
	projectID  int64
	issueUID   string
	sourceUID  string
	sourceHash string
}

// sourceUIDFor names the offer after the issue's latest content event. Content
// that returns after an edit, such as a revert, has the same artifact digest,
// but a peer may have pruned that artifact when it retained the intervening
// one, whether or not it acknowledged the original offer and whichever
// instance authored the edits. Each content incarnation therefore gets its own
// identity, while retries of the same retention reuse it.
func (o artifactReoffer) sourceUIDFor(ctx context.Context, tx db.Transaction) (string, error) {
	var generation string
	err := tx.QueryRowContext(ctx, `SELECT uid FROM events WHERE project_id=$1 AND issue_uid=$2 AND type IN ('issue.created','issue.snapshot','issue.updated','issue.restated','issue.restored') ORDER BY id DESC LIMIT 1`, o.projectID, o.issueUID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return o.sourceUID, nil
	}
	if err != nil {
		return "", fmt.Errorf("read artifact offer generation: %w", err)
	}
	return o.sourceHash + ":" + generation, nil
}

// queueRelayBodyTx retains immutable bodies even after acknowledgment, so event
// compaction and lost replies cannot change retry identity or creation history.
func queueRelayBodyTx(ctx context.Context, tx db.Transaction, projectID int64, projectUID, stream, sourceUID, sourceHash string, body []byte, instanceUID string, selected ...db.FederationEnrollment) error {
	if feddb.RelayStateCapture(ctx) {
		return nil
	}
	var reoffer *artifactReoffer
	if stream == db.RelayStreamArtifact {
		if forwarded := feddb.RelayArtifactSourceUID(ctx); forwarded != "" {
			sourceUID = forwarded
		} else if sourceUID == sourceHash {
			var manifest embedding.ArtifactManifest
			if err := json.Unmarshal(body, &manifest); err != nil {
				return err
			}
			reoffer = &artifactReoffer{projectID: projectID, issueUID: manifest.IssueUID, sourceUID: sourceUID, sourceHash: sourceHash}
		}
	}
	grants := selected
	if len(selected) == 0 {
		queryer, ok := tx.(interface {
			QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		})
		if !ok {
			return errors.New("relay transaction cannot list enrollments")
		}
		rows, err := queryer.QueryContext(ctx, federationEnrollmentSelect+` WHERE project_id=$1 AND relay_protocol_version=1 AND revoked_at IS NULL ORDER BY id`, projectID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var grant db.FederationEnrollment
			grant, err = scanFederationEnrollment(rows)
			if err != nil {
				break
			}
			grants = append(grants, grant)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, projectID))
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		// Retain local write intent while transport is paused or revoked.
		// Emission and acceptance still require the current upstream grant.
		if err == nil && binding.Role == db.FederationRoleSpoke && binding.RelayConfig != nil {
			c := binding.RelayConfig
			if err := c.Validate(instanceUID); err != nil {
				return err
			}
			grants = append(grants, db.FederationEnrollment{ProjectID: &projectID, RelayBindingUID: c.BindingUID, RelayProtocolVersion: c.ProtocolVersion, RelayResetEpoch: c.ResetEpoch, SpokeInstanceUID: c.UpstreamInstanceUID})
		}
	}
	if len(grants) == 0 {
		return nil
	}
	// Outbox ids are the hop sequence numbers, and a receiver refuses any
	// sequence at or below its accepted prefix. Hold the same transaction lock
	// as event writes so a row that takes a lower id cannot commit after a
	// higher one was already sent. Event and restore writers already hold it;
	// artifact and receipt writers take it here.
	if err := lockEventSequenceTx(ctx, tx); err != nil {
		return err
	}
	pin, err := rootPinTx(ctx, tx, projectUID, "")
	if err != nil {
		return err
	}
	path := feddb.RelayForwardPath(ctx)
	if len(path) == 0 {
		path = []string{instanceUID}
		if stream == db.RelayStreamEvent {
			source, err := db.DecodeRelaySourceEvent(body)
			if err != nil {
				return err
			}
			if source.OriginInstanceUID != instanceUID {
				path = []string{source.OriginInstanceUID, instanceUID}
			}
		}
	}
	baseSourceUID := sourceUID
grantLoop:
	for _, grant := range grants {
		if slices.Contains(path, grant.SpokeInstanceUID) {
			continue
		}
		sourceUID = baseSourceUID
		if reoffer != nil {
			if sourceUID, err = reoffer.sourceUIDFor(ctx, tx); err != nil {
				return err
			}
		}
		if stream == db.RelayStreamEvent {
			source, err := db.DecodeRelaySourceEvent(body)
			if err != nil {
				return err
			}
			if source.OriginInstanceUID == grant.SpokeInstanceUID {
				continue
			}
		}
		var id int64
		for {
			if _, err := tx.ExecContext(ctx, `INSERT INTO federation_relay_outbox(project_uid,binding_uid,stream,reset_epoch,source_uid,source_hash,envelope) VALUES($1,$2,$3,$4,$5,$6,'') ON CONFLICT(binding_uid,stream,reset_epoch,source_uid) DO NOTHING`, projectUID, grant.RelayBindingUID, stream, grant.RelayResetEpoch, sourceUID, sourceHash); err != nil {
				return err
			}
			var retained string
			if err := tx.QueryRowContext(ctx, `SELECT id,envelope FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND source_uid=$4`, grant.RelayBindingUID, stream, grant.RelayResetEpoch, sourceUID).Scan(&id, &retained); err != nil {
				return err
			}
			if retained == "" {
				break
			}
			var old db.RelayEnvelope
			if err := json.Unmarshal([]byte(retained), &old); err != nil {
				return err
			}
			if old.SourceHash != sourceHash {
				return fmt.Errorf("conflicting relay source %s", sourceUID)
			}
			if stream != db.RelayStreamReceipt || bytes.Equal(old.Body, body) {
				continue grantLoop
			}
			var receipt db.AttributionReceipt
			if err := json.Unmarshal(body, &receipt); err != nil {
				return err
			}
			revisionUID, err := feddb.RelayReceiptRevisionUID(receipt)
			if err != nil {
				return err
			}
			if sourceUID == revisionUID {
				return fmt.Errorf("conflicting relay receipt %s", sourceUID)
			}
			sourceUID = revisionUID
		}
		authority := db.RelayHopAuthority{BindingUID: grant.RelayBindingUID, ProjectUID: projectUID, AuthorityUID: pin.AuthorityUID, SenderInstanceUID: instanceUID, ReceiverInstanceUID: grant.SpokeInstanceUID, Epoch: grant.RelayResetEpoch}
		envelope, err := db.SealRelayEnvelope(db.RelayEnvelope{Version: db.RelayProtocolVersion, BindingUID: authority.BindingUID, ProjectUID: authority.ProjectUID, AuthorityUID: authority.AuthorityUID, SenderInstanceUID: authority.SenderInstanceUID, ReceiverInstanceUID: authority.ReceiverInstanceUID, Epoch: authority.Epoch, Sequence: id, Stream: stream, Path: path, SourceUID: sourceUID, SourceHash: sourceHash, Body: body})
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_relay_outbox SET envelope=$1 WHERE id=$2`, string(encoded), id); err != nil {
			return err
		}
	}
	return nil
}
