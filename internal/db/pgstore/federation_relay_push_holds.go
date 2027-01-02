package pgstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// ActiveRelayPushHolds returns all unresolved per-task push holds for bindingUID.
func (s *Store) ActiveRelayPushHolds(ctx context.Context, bindingUID string) ([]db.RelayPushHold, error) {
	var holds []db.RelayPushHold
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		holds, txErr = feddb.ActiveRelayPushHoldsTx(ctx, tx, bindingUID)
		return mapSQLError(txErr, nil)
	})
	return holds, err
}

// HoldRelayPushQuarantine records a per-task relay push hold under the live
// upstream relay grant fence.
func (s *Store) HoldRelayPushQuarantine(ctx context.Context, p db.HoldRelayPushQuarantineParams) (db.FederationQuarantine, db.RelayPushHold, error) {
	var q db.FederationQuarantine
	var hold db.RelayPushHold
	err := s.relayTx(ctx, func(tx *sql.Tx) error {
		q, hold = db.FederationQuarantine{}, db.RelayPushHold{}
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := s.upstreamRelayGrantTx(ctx, tx, p.BindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || *grant.ProjectID != p.ProjectID || grant.RelayResetEpoch != p.ResetEpoch {
			return db.ErrNotFound
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, p.ProjectID).Scan(&projectUID); err != nil {
			return mapSQLError(err, nil)
		}
		superseded, _, err := s.relayReset(tx).SupersededDeliveries(ctx, projectUID, p.BindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, p.ResetEpoch, p.ResetEpoch)
		q, hold, err = feddb.HoldRelayPushQuarantineTx(ctx, tx, projectUID, p, boundary)
		return mapSQLError(err, nil)
	})
	return q, hold, err
}

// AbsorbHeldRelayOutboxEvents folds any newly queued outbox rows sharing a
// subject with an active push hold into that hold before emission.
func (s *Store) AbsorbHeldRelayOutboxEvents(ctx context.Context, projectID int64, bindingUID string, epoch int64) (int, error) {
	var absorbed int
	err := s.relayTx(ctx, func(tx *sql.Tx) error {
		absorbed = 0
		if err := lockProjectAccess(ctx, tx); err != nil {
			return err
		}
		grant, err := s.upstreamRelayGrantTx(ctx, tx, bindingUID)
		if err != nil {
			return err
		}
		if grant.ProjectID == nil || *grant.ProjectID != projectID || grant.RelayResetEpoch != epoch {
			return db.ErrNotFound
		}
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
			return mapSQLError(err, nil)
		}
		superseded, _, err := s.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
		absorbed, err = feddb.AbsorbHeldRelayOutboxEventsTx(ctx, tx, projectID, bindingUID, epoch, boundary)
		return mapSQLError(err, nil)
	})
	return absorbed, err
}

// HasSendableRelayOutboxEvents reports whether at least one unacknowledged,
// non-held event outbox row remains to send on bindingUID at epoch.
func (s *Store) HasSendableRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (bool, error) {
	var sendable bool
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var projectUID string
		err := tx.QueryRowContext(ctx, `SELECT project_uid FROM federation_relay_outbox WHERE binding_uid=$1 AND stream=$2 AND reset_epoch=$3 AND acknowledged=0 LIMIT 1`, bindingUID, db.RelayStreamEvent, epoch).Scan(&projectUID)
		if errors.Is(err, sql.ErrNoRows) {
			sendable = false
			return nil
		}
		if err != nil {
			return mapSQLError(err, nil)
		}
		superseded, _, err := s.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
		sendable, err = feddb.HasSendableRelayOutboxEventsTx(ctx, tx, bindingUID, epoch, boundary)
		return mapSQLError(err, nil)
	})
	return sendable, err
}

// ReopenedRelayIssuesAfter inspects remaining unacknowledged non-held event
// outbox rows after afterSeq for any close/reopen spans crossing the page.
func (s *Store) ReopenedRelayIssuesAfter(ctx context.Context, bindingUID string, epoch int64, afterSeq int64, closedIssues []string) (db.RelayTrailingReopenSpan, error) {
	var span db.RelayTrailingReopenSpan
	err := s.withRepeatableReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		span, txErr = feddb.ReopenedRelayIssuesAfterTx(ctx, tx, bindingUID, epoch, afterSeq, closedIssues)
		return mapSQLError(txErr, nil)
	})
	return span, err
}

// DeferRelayOutboxGroup moves the connected subject group of seedSubjects to
// the tail of federation_relay_outbox at epoch with fresh sequence numbers.
func (s *Store) DeferRelayOutboxGroup(ctx context.Context, bindingUID string, epoch int64, seedSubjects []string) (int, error) {
	var moved int
	err := s.relayTx(ctx, func(tx *sql.Tx) error {
		moved = 0
		grant, err := s.relayGrantTx(ctx, tx, bindingUID, "pull")
		if err != nil {
			return err
		}
		if grant.ID != 0 || grant.RelayResetEpoch != epoch {
			return db.ErrNotFound
		}
		projectID := *grant.ProjectID
		var projectUID string
		if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
			return mapSQLError(err, nil)
		}
		superseded, _, err := s.relayReset(tx).SupersededDeliveries(ctx, projectUID, bindingUID)
		if err != nil {
			return err
		}
		boundary := superseded.BoundaryFor(db.RelayStreamEvent, epoch, epoch)
		moved, err = feddb.DeferRelayOutboxGroupTx(ctx, tx, bindingUID, epoch, boundary, seedSubjects, func(ctx context.Context, tx *sql.Tx, envelopes []db.RelayEnvelope) error {
			for _, env := range envelopes {
				if err := queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, env.Path), tx, projectID, projectUID, db.RelayStreamEvent, env.SourceUID, env.SourceHash, env.Body, s.instanceUID, grant); err != nil {
					return err
				}
			}
			return nil
		})
		return mapSQLError(err, nil)
	})
	return moved, err
}

func (s *Store) releaseRelayPushHoldTx(ctx context.Context, tx *sql.Tx, projectID int64, quarantineID int64) error {
	binding, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, projectID))
	if errors.Is(err, db.ErrNotFound) || binding.RelayConfig == nil {
		return nil
	}
	if err != nil {
		return err
	}
	cfg := binding.RelayConfig
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return mapSQLError(err, nil)
	}
	upstreamGrant := db.FederationEnrollment{
		ProjectID:            &projectID,
		RelayBindingUID:      cfg.BindingUID,
		RelayProtocolVersion: cfg.ProtocolVersion,
		RelayResetEpoch:      cfg.ResetEpoch,
		SpokeInstanceUID:     cfg.UpstreamInstanceUID,
	}
	return mapSQLError(feddb.ReleaseRelayPushHoldTx(ctx, tx, cfg.BindingUID, cfg.ResetEpoch, quarantineID, func(ctx context.Context, tx *sql.Tx, hold db.RelayPushHold) error {
		needsMaterialize := false
		for _, env := range hold.Envelopes {
			source, err := db.DecodeRelaySourceEvent(env.Body)
			if err != nil {
				return err
			}
			var receipted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2 AND content_hash=$3)`, projectUID, source.EventUID, source.ContentHash).Scan(&receipted); err != nil {
				return err
			}
			if receipted {
				continue
			}
			var hasEvent bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE project_id=$1 AND uid=$2)`, projectID, source.EventUID).Scan(&hasEvent); err != nil {
				return err
			}
			if !hasEvent {
				if err := lockEventSequenceTx(ctx, tx); err != nil {
					return err
				}
				if err := (relayResetBackend{d: s, tx: tx}).InsertRelayResetEvent(ctx, projectID, source); err != nil {
					return err
				}
				if source.OriginInstanceUID == s.instanceUID {
					stored, scanErr := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.project_id=$1 AND e.uid=$2`, projectID, source.EventUID))
					if scanErr == nil {
						if err := s.retainPendingCreationTx(ctx, tx, stored); err != nil {
							return err
						}
					}
				}
				needsMaterialize = true
			}
			if err := queueRelayBodyTx(feddb.WithRelayForwardPath(ctx, env.Path), tx, projectID, projectUID, db.RelayStreamEvent, env.SourceUID, env.SourceHash, env.Body, s.instanceUID, upstreamGrant); err != nil {
				return err
			}
		}
		if needsMaterialize {
			return s.materializeFederatedProjectTx(ctx, tx, projectID, true, nil, nil)
		}
		return nil
	}), nil)
}
