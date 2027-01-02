package sqlitestore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// ActiveRelayPushHolds returns all unresolved per-task push holds for bindingUID.
func (d *Store) ActiveRelayPushHolds(ctx context.Context, bindingUID string) ([]db.RelayPushHold, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.ActiveRelayPushHoldsTx(ctx, tx, bindingUID)
}

// HoldRelayPushQuarantine records a per-task relay push hold under the live
// upstream relay grant fence.
func (d *Store) HoldRelayPushQuarantine(ctx context.Context, p db.HoldRelayPushQuarantineParams) (db.FederationQuarantine, db.RelayPushHold, error) {
	var q db.FederationQuarantine
	var hold db.RelayPushHold
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		q, hold = db.FederationQuarantine{}, db.RelayPushHold{}
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := d.upstreamRelayGrantTx(ctx, tx, p.BindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || *grant.ProjectID != p.ProjectID || grant.RelayResetEpoch != p.ResetEpoch {
			return db.ErrNotFound
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, p.ProjectID).Scan(&projectUID); err != nil {
			return err
		}
		superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, p.BindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, p.ResetEpoch, p.ResetEpoch)
		q, hold, err = feddb.HoldRelayPushQuarantineTx(ctx, tx, projectUID, p, boundary)
		return err
	})
	return q, hold, err
}

// AbsorbHeldRelayOutboxEvents folds any newly queued outbox rows sharing a
// subject with an active push hold into that hold before emission.
func (d *Store) AbsorbHeldRelayOutboxEvents(ctx context.Context, projectID int64, bindingUID string, epoch int64) (int, error) {
	var absorbed int
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		absorbed = 0
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := d.upstreamRelayGrantTx(ctx, tx, bindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || *grant.ProjectID != projectID || grant.RelayResetEpoch != epoch {
			return db.ErrNotFound
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, projectID).Scan(&projectUID); err != nil {
			return err
		}
		superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
		absorbed, err = feddb.AbsorbHeldRelayOutboxEventsTx(ctx, tx, projectID, bindingUID, epoch, boundary)
		return err
	})
	return absorbed, err
}

// HasSendableRelayOutboxEvents reports whether at least one unacknowledged,
// non-held event outbox row remains to send on bindingUID at epoch.
func (d *Store) HasSendableRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (bool, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var projectUID string
	err = tx.QueryRowContext(ctx, `SELECT project_uid FROM federation_relay_outbox WHERE binding_uid=? AND stream=? AND reset_epoch=? AND acknowledged=0 LIMIT 1`, bindingUID, db.RelayStreamEvent, epoch).Scan(&projectUID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
	if err != nil {
		return false, err
	}
	boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
	return feddb.HasSendableRelayOutboxEventsTx(ctx, tx, bindingUID, epoch, boundary)
}

// ReopenedRelayIssuesAfter inspects remaining unacknowledged non-held event
// outbox rows after afterSeq for any close/reopen spans crossing the page.
func (d *Store) ReopenedRelayIssuesAfter(ctx context.Context, bindingUID string, epoch int64, afterSeq int64, closedIssues []string) (db.RelayTrailingReopenSpan, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.RelayTrailingReopenSpan{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return feddb.ReopenedRelayIssuesAfterTx(ctx, tx, bindingUID, epoch, afterSeq, closedIssues)
}

// DeferRelayOutboxGroup moves the connected subject group of seedSubjects to
// the tail of federation_relay_outbox at epoch with fresh sequence numbers.
func (d *Store) DeferRelayOutboxGroup(ctx context.Context, bindingUID string, epoch int64, seedSubjects []string) (int, error) {
	var moved int
	err := d.relayTx(ctx, func(tx *sql.Tx) error {
		moved = 0
		grant, err := d.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		if grant.ID != 0 || grant.RelayResetEpoch != epoch {
			return db.ErrNotFound
		}
		projectID := *grant.ProjectID
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, projectID).Scan(&projectUID); err != nil {
			return err
		}
		superseded, _, err := d.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
		moved, err = feddb.DeferRelayOutboxGroupTx(ctx, tx, bindingUID, epoch, boundary, seedSubjects, func(ctx context.Context, tx *sql.Tx, envelopes []db.RelayEnvelope) error {
			for _, env := range envelopes {
				if err := queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, env.Path), tx, projectID, projectUID, db.RelayStreamEvent, env.SourceUID, env.SourceHash, env.Body, d.instanceUID, grant); err != nil {
					return err
				}
			}
			return nil
		})
		return err
	})
	return moved, err
}

func (d *Store) releaseRelayPushHoldTx(ctx context.Context, tx *sql.Tx, projectID int64, quarantineID int64) error {
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=?`, projectID))
	if errors.Is(err, db.ErrNotFound) || binding.RelayConfig == nil {
		return nil
	}
	if err != nil {
		return err
	}
	cfg := binding.RelayConfig
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=?`, projectID).Scan(&projectUID); err != nil {
		return err
	}
	upstreamGrant := db.FederationEnrollment{
		ProjectID:            &projectID,
		RelayBindingUID:      cfg.BindingUID,
		RelayProtocolVersion: cfg.ProtocolVersion,
		RelayResetEpoch:      cfg.ResetEpoch,
		SpokeInstanceUID:     cfg.UpstreamInstanceUID,
	}
	return feddb.ReleaseRelayPushHoldTx(ctx, tx, cfg.BindingUID, cfg.ResetEpoch, quarantineID, func(ctx context.Context, tx *sql.Tx, hold db.RelayPushHold) error {
		needsMaterialize := false
		for _, env := range hold.Envelopes {
			source, err := db.DecodeRelaySourceEvent(env.Body)
			if err != nil {
				return err
			}
			var receipted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=? AND event_uid=? AND content_hash=?)`, projectUID, source.EventUID, source.ContentHash).Scan(&receipted); err != nil {
				return err
			}
			if receipted {
				continue
			}
			var hasEvent bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE project_id=? AND uid=?)`, projectID, source.EventUID).Scan(&hasEvent); err != nil {
				return err
			}
			if !hasEvent {
				if err := (relayResetBackend{d: d, tx: tx}).InsertRelayResetEvent(ctx, projectID, source); err != nil {
					return err
				}
				if source.OriginInstanceUID == d.instanceUID {
					stored, scanErr := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=? AND e.uid=?`, projectID, source.EventUID))
					if scanErr == nil {
						if err := d.retainPendingCreationTx(ctx, tx, stored); err != nil {
							return err
						}
					}
				}
				needsMaterialize = true
			}
			if err := queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, env.Path), tx, projectID, projectUID, db.RelayStreamEvent, env.SourceUID, env.SourceHash, env.Body, d.instanceUID, upstreamGrant); err != nil {
				return err
			}
		}
		if needsMaterialize {
			return d.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
		}
		return nil
	})
}
