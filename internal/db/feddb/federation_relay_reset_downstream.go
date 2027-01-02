package feddb

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// RelayDeliveryRow is one unacknowledged outbox delivery owed to a downstream
// grant, with whether the root has already receipted its source.
type RelayDeliveryRow struct {
	ID                int64
	Stream            string
	SourceUID         string
	SourceHash        string
	OriginInstanceUID string
	HasReceipt        bool
}

func filterUnsupersededDeliveries(deliveries []RelayDeliveryRow, epoch int64, superseded db.RelayResetSupersededDeliveries, rollbackAuthorityUID string) []RelayDeliveryRow {
	out := make([]RelayDeliveryRow, 0, len(deliveries))
	for _, d := range deliveries {
		if superseded.Epoch == epoch && superseded.ThroughID > 0 && d.ID > 0 && d.ID <= superseded.ThroughID && (d.Stream == db.RelayStreamEvent || d.Stream == db.RelayStreamArtifact) {
			continue
		}
		// During root rollback reconciliation, root-authored events came from
		// the root authority itself and are superseded by the replacement
		// signed root checkpoint even when their receipt has not arrived yet or
		// was displaced during rollback.
		if rollbackAuthorityUID != "" && d.Stream == db.RelayStreamEvent && d.OriginInstanceUID == rollbackAuthorityUID {
			continue
		}
		out = append(out, d)
	}
	return out
}

// RelayOutboxEpochSummary describes one downstream grant's outbox epoch at
// the moment a forwarded reset supersedes it.
type RelayOutboxEpochSummary struct {
	// ThroughID is the greatest outbox row ID retained for the epoch.
	ThroughID               int64
	UnacknowledgedEvents    int
	UnacknowledgedArtifacts int
}

// RelayRetainedPostCheckpoint holds root-accepted work that arrived after the
// installed checkpoint was captured and therefore is absent from its snapshot.
type RelayRetainedPostCheckpoint struct {
	Events   []db.RemoteEvent
	Receipts []db.AttributionReceipt
}

// RelayDownstreamOwesRootWork refuses to move a downstream grant into a new
// epoch while it holds an unacknowledged delivery the installed checkpoint
// cannot stand in for; RelayDeliverySupersedable decides per row. The error
// names the enrollment and stream so an operator can let it synchronize or
// revoke it.
func RelayDownstreamOwesRootWork(grant db.FederationEnrollment, deliveries []RelayDeliveryRow, rootAccepted map[string]string) error {
	for _, delivery := range deliveries {
		if RelayDeliverySupersedable(delivery.Stream, delivery.SourceUID, delivery.SourceHash, delivery.HasReceipt, rootAccepted) {
			continue
		}
		return fmt.Errorf("%w: downstream enrollment %s still holds %s deliveries the root has not accepted; let it synchronize or revoke it, then retry", db.ErrFederationResetBlockedByPendingPush, grant.RelayBindingUID, delivery.Stream)
	}
	return nil
}

// DownstreamGrants lists the active downstream enrollments that a root reset
// installation carries into a new epoch. An enrollment still owed event
// deliveries the root has not accepted cannot be transitioned: no checkpoint
// stands in for that work, so installation is refused until the downstream
// synchronizes or is revoked.
func (p RelayResetProtocol) DownstreamGrants(ctx context.Context, projectID int64, rootAccepted map[string]string, rootRollback bool) ([]db.FederationEnrollment, error) {
	projectUID, err := p.Backend.ProjectUID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var rollbackAuthorityUID string
	if rootRollback {
		pin, err := p.Backend.RootPin(ctx, projectUID, "")
		if err != nil {
			return nil, err
		}
		rollbackAuthorityUID = pin.AuthorityUID
	}
	grants, err := p.Backend.RelayActiveDownstreamGrants(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		deliveries, err := p.Backend.RelayUnacknowledgedDeliveries(ctx, grant.RelayBindingUID, grant.RelayResetEpoch)
		if err != nil {
			return nil, err
		}
		superseded, _, err := p.SupersededDeliveries(ctx, projectUID, grant.RelayBindingUID)
		if err != nil {
			return nil, err
		}
		deliveries = filterUnsupersededDeliveries(deliveries, grant.RelayResetEpoch, superseded, rollbackAuthorityUID)
		if err := RelayDownstreamOwesRootWork(grant, deliveries, rootAccepted); err != nil {
			return nil, err
		}
	}
	return grants, nil
}

// ForwardToDownstream prepares one downstream enrollment's next epoch from
// the checkpoint this relay just installed, without checking the child's
// credential: a suspended child must not block its relay. Event and artifact deliveries the downstream had not
// acknowledged are superseded by that checkpoint: they stay in the outbox as
// history and the recorded boundary keeps them from being offered again.
// Receipts stay owed, and root-accepted work newer than the checkpoint is
// queued in the new epoch.
func (p RelayResetProtocol) ForwardToDownstream(ctx context.Context, grant db.FederationEnrollment, pin db.RootKeyPin, retained RelayRetainedPostCheckpoint) error {
	if grant.ProjectID == nil {
		return db.ErrNotFound
	}
	summary, err := p.Backend.RelayOutboxEpochSummary(ctx, grant.RelayBindingUID, grant.RelayResetEpoch)
	if err != nil {
		return fmt.Errorf("count superseded relay deliveries: %w", err)
	}
	record := db.RelayResetSupersededDeliveries{Epoch: grant.RelayResetEpoch, ThroughID: summary.ThroughID, Events: summary.UnacknowledgedEvents, Artifacts: summary.UnacknowledgedArtifacts}
	// An earlier installation may already have seeded the next epoch from a
	// checkpoint that is now obsolete. Nothing in it was emitted, because the
	// first new-epoch request would have activated the grant, so replace it
	// whole. A re-forward of the same installed checkpoint keeps its seed.
	if err := p.Backend.DeleteUnemittedRelayOutbox(ctx, grant.RelayBindingUID, grant.RelayResetEpoch+1); err != nil {
		return fmt.Errorf("discard superseded forward seed: %w", err)
	}
	checkpoint, err := p.PrepareForwardedCheckpoint(ctx, grant, pin, 0)
	if err != nil {
		return err
	}
	record.NextEpoch = checkpoint.Translation.Authority.Epoch
	record.SnapshotUID = checkpoint.Manifest.SnapshotUID
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := p.Backend.PutMeta(ctx, db.RelayResetSupersededMetadataKey(pin.ProjectUID, grant.RelayBindingUID), string(raw)); err != nil {
		return fmt.Errorf("record superseded relay deliveries: %w", err)
	}
	grant.RelayResetEpoch = record.NextEpoch
	for _, event := range retained.Events {
		body, err := db.EncodeRelaySourceEvent(event)
		if err != nil {
			return err
		}
		queued := RelayQueuedBody{ProjectID: *grant.ProjectID, ProjectUID: pin.ProjectUID, Stream: db.RelayStreamEvent, SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body, Grant: grant}
		if err := p.Backend.QueueRelayBody(ctx, queued); err != nil {
			return err
		}
	}
	for _, receipt := range retained.Receipts {
		body, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		queued := RelayQueuedBody{ProjectID: *grant.ProjectID, ProjectUID: pin.ProjectUID, Stream: db.RelayStreamReceipt, SourceUID: receipt.EventUID, SourceHash: receipt.ContentHash, Body: body, Grant: grant}
		if err := p.Backend.QueueRelayBody(ctx, queued); err != nil {
			return err
		}
	}
	return nil
}
