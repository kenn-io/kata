package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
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

// RelayRootRollbackActive reports whether projectUID's currently installed
// root checkpoint carries an active root-rollback marker without decoding the
// full checkpoint snapshot on ordinary metadata polls.
func (d *Store) RelayRootRollbackActive(ctx context.Context, projectUID string) (bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.RelayRootRollbackActiveTx(ctx, tx, projectUID)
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

func (b relayResetBackend) RelayPendingLocalEvents(ctx context.Context, projectID int64, projectUID string, bindingUID string, epoch int64, originUID string, allowForwarded, ignoreHeld bool) ([]feddb.RelayPreservedEvent, []feddb.RelayPreservedArtifact, bool, error) {
	var heldUIDs map[string]bool
	if ignoreHeld {
		var err error
		heldUIDs, err = feddb.HeldRelaySourceUIDsTx(ctx, b.tx, bindingUID)
		if err != nil {
			return nil, nil, false, err
		}
	}
	var otherStream bool
	if err := b.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM federation_relay_outbox WHERE binding_uid=? AND reset_epoch<=? AND acknowledged=0 AND stream NOT IN (?,?))`,
		bindingUID, epoch, db.RelayStreamEvent, db.RelayStreamArtifact,
	).Scan(&otherStream); err != nil {
		return nil, nil, false, err
	}
	if otherStream {
		return nil, nil, true, nil
	}
	rows, err := b.tx.QueryContext(ctx,
		`SELECT source_uid, envelope FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch<=? AND acknowledged=0 ORDER BY id ASC`,
		bindingUID, db.RelayStreamEvent, epoch,
	)
	if err != nil {
		return nil, nil, false, err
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
			return nil, nil, false, err
		}
		if heldUIDs[row.uid] {
			continue
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, false, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, false, err
	}
	localEvents := make([]feddb.RelayPreservedEvent, 0, len(pending))
	for _, row := range pending {
		var env db.RelayEnvelope
		if err := json.Unmarshal([]byte(row.envelope), &env); err != nil || len(env.Path) == 0 {
			return nil, nil, true, nil
		}
		ev, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, row.uid))
		if err != nil {
			return nil, nil, true, nil
		}
		if env.SourceUID != ev.UID || env.SourceHash != ev.ContentHash {
			return nil, nil, true, nil
		}
		if !allowForwarded && ev.OriginInstanceUID != originUID {
			return nil, nil, true, nil
		}
		localEvents = append(localEvents, feddb.RelayPreservedEvent{
			Event: db.RemoteEventFromStored(ev),
			Path:  env.Path,
		})
	}
	artRows, err := b.tx.QueryContext(ctx,
		`SELECT source_hash, envelope FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch<=? AND acknowledged=0 ORDER BY id ASC`,
		bindingUID, db.RelayStreamArtifact, epoch,
	)
	if err != nil {
		return nil, nil, false, err
	}
	var pendingArtRows []pendingRow
	for artRows.Next() {
		var row pendingRow
		if err := artRows.Scan(&row.uid, &row.envelope); err != nil {
			_ = artRows.Close()
			return nil, nil, false, err
		}
		pendingArtRows = append(pendingArtRows, row)
	}
	if err := artRows.Err(); err != nil {
		_ = artRows.Close()
		return nil, nil, false, err
	}
	if err := artRows.Close(); err != nil {
		return nil, nil, false, err
	}
	var localArtifacts []feddb.RelayPreservedArtifact
	seenArt := make(map[string]struct{}, len(pendingArtRows))
	for _, row := range pendingArtRows {
		if _, dup := seenArt[row.uid]; dup {
			continue
		}
		var env db.RelayEnvelope
		if err := json.Unmarshal([]byte(row.envelope), &env); err != nil || len(env.Path) == 0 {
			continue
		}
		var manifest string
		err := b.tx.QueryRowContext(ctx,
			`SELECT manifest FROM federation_embedding_artifacts WHERE project_uid=? AND digest=? AND staging_expires_at IS NULL`,
			projectUID, row.uid,
		).Scan(&manifest)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, false, err
		}
		seenArt[row.uid] = struct{}{}
		localArtifacts = append(localArtifacts, feddb.RelayPreservedArtifact{
			Digest:   row.uid,
			Manifest: manifest,
			Path:     env.Path,
		})
	}
	return localEvents, localArtifacts, false, nil
}

func (b relayResetBackend) RequeueLocalRelayArtifact(ctx context.Context, projectID int64, projectUID string, preserved feddb.RelayPreservedArtifact, grants ...db.FederationEnrollment) error {
	var rawManifest, title, body string
	err := b.tx.QueryRowContext(ctx,
		`SELECT a.manifest, i.title, i.body
		 FROM federation_embedding_artifacts a
		 JOIN issues i ON i.uid=a.issue_uid AND i.project_id=?
		 WHERE a.project_uid=? AND a.digest=? AND a.staging_expires_at IS NULL AND i.deleted_at IS NULL`,
		projectID, projectUID, preserved.Digest,
	).Scan(&rawManifest, &title, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var manifest embedding.ArtifactManifest
	if json.Unmarshal([]byte(rawManifest), &manifest, json.RejectUnknownMembers(true)) != nil ||
		embedding.ValidateArtifactManifest(manifest) != nil ||
		manifest.ProjectUID != projectUID ||
		manifest.Digest != preserved.Digest ||
		manifest.InputHash != embedding.ArtifactInputHash(embedding.EmbedText(title, body)) {
		return nil
	}
	return queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, preserved.Path), b.tx, projectID, projectUID, db.RelayStreamArtifact, preserved.Digest, preserved.Digest, []byte(rawManifest), b.d.instanceUID, grants...)
}

func (b relayResetBackend) RetireLocalRelayOutbox(ctx context.Context, bindingUID string, throughEpoch int64) error {
	_, err := b.tx.ExecContext(ctx,
		`UPDATE federation_relay_outbox SET emitted=1, acknowledged=1 WHERE binding_uid=? AND reset_epoch<=? AND acknowledged=0`,
		bindingUID, throughEpoch,
	)
	return err
}

func (b relayResetBackend) DeleteUnacknowledgedRelayOutbox(ctx context.Context, bindingUID string, epoch int64) error {
	if _, err := b.tx.ExecContext(ctx,
		`DELETE FROM federation_relay_outbox WHERE binding_uid=? AND reset_epoch=? AND acknowledged=0`,
		bindingUID, epoch,
	); err != nil {
		return err
	}
	_, err := b.tx.ExecContext(ctx,
		`UPDATE federation_relay_cursors SET emitted_through=acknowledged_through WHERE binding_uid=? AND reset_epoch=?`,
		bindingUID, epoch,
	)
	return err
}

func (b relayResetBackend) RequeueLocalRelayEvent(ctx context.Context, projectID int64, projectUID string, preserved feddb.RelayPreservedEvent, upstreamGrant db.FederationEnrollment) error {
	event := preserved.Event
	if err := b.InsertRelayResetEvent(ctx, projectID, event); err != nil {
		return err
	}
	// Restore pending creation attribution for local creations so they stay
	// pending -> verified without regressing through legacy.
	if event.OriginInstanceUID == b.d.instanceUID {
		stored, err := scanEvent(b.tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, event.EventUID))
		if err == nil {
			if err := b.d.retainPendingCreationTx(ctx, b.tx, stored); err != nil {
				return err
			}
		}
	}
	body, err := db.EncodeRelaySourceEvent(event)
	if err != nil {
		return err
	}
	return queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, preserved.Path), b.tx, projectID, projectUID, db.RelayStreamEvent, event.EventUID, event.ContentHash, body, b.d.instanceUID, upstreamGrant)
}
