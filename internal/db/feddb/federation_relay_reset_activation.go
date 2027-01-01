package feddb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// RelayReceiptEnvelopeLiveTx reports whether an unacknowledged receipt outbox
// envelope still matches the project's live provenance receipt. Lookups use the
// signed receipt's EventUID rather than the outbox source_uid so reissued
// receipts (stored under eventUID:digest) remain eligible while rolled-back,
// purged, or displaced receipts are dropped instead of carried into a reset
// epoch.
func RelayReceiptEnvelopeLiveTx(ctx context.Context, tx db.Transaction, rawEnvelope string) (bool, error) {
	var env db.RelayEnvelope
	if err := json.Unmarshal([]byte(rawEnvelope), &env, json.RejectUnknownMembers(true)); err != nil {
		return false, err
	}
	var queued db.AttributionReceipt
	if err := json.Unmarshal(env.Body, &queued); err != nil {
		return false, err
	}
	var rawLive string
	err := tx.QueryRowContext(ctx,
		`SELECT receipt FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2 AND content_hash=$3`,
		queued.ProjectUID, queued.EventUID, queued.ContentHash,
	).Scan(&rawLive)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var live db.AttributionReceipt
	if err := json.Unmarshal([]byte(rawLive), &live); err != nil {
		return false, err
	}
	return queued.ResetEpoch == live.ResetEpoch &&
		queued.Sequence == live.Sequence &&
		queued.KeyID == live.KeyID &&
		queued.ContentHash == live.ContentHash, nil
}

// SupersededDeliveries loads the record of deliveries a root or forwarded reset
// superseded for one downstream grant. Absence means nothing is hidden.
func (p RelayResetProtocol) SupersededDeliveries(ctx context.Context, projectUID, bindingUID string) (db.RelayResetSupersededDeliveries, bool, error) {
	raw, found, err := p.Backend.Meta(ctx, db.RelayResetSupersededMetadataKey(projectUID, bindingUID))
	if err != nil || !found {
		return db.RelayResetSupersededDeliveries{}, false, err
	}
	var record db.RelayResetSupersededDeliveries
	if err := json.Unmarshal([]byte(raw), &record, json.RejectUnknownMembers(true)); err != nil {
		return db.RelayResetSupersededDeliveries{}, false, err
	}
	return record, true, nil
}

// RelayActivationRequested decides whether a peer's requested epoch activates
// the grant's prepared checkpoint. No request, or the current epoch, keeps the
// grant where it is; only the next epoch activates; anything else is an
// invalid request.
func RelayActivationRequested(requested, current int64) (bool, error) {
	if requested == 0 || requested == current {
		return false, nil
	}
	if requested != current+1 {
		return false, db.ErrFederationIngestValidation
	}
	return true, nil
}

// ActivateCheckpoint moves a grant into its prepared checkpoint epoch on the
// first authenticated new-epoch operation. Preparing a checkpoint does not
// retire the peer's old namespace: late old-epoch intent can still drain,
// preserving its emitted envelopes and source identity.
func (p RelayResetProtocol) ActivateCheckpoint(ctx context.Context, grant db.FederationEnrollment) (db.FederationEnrollment, error) {
	requested := RelayRequestedEpoch(ctx)
	activate, err := RelayActivationRequested(requested, grant.RelayResetEpoch)
	if err != nil || !activate {
		return grant, err
	}
	projectUID, err := p.Backend.ProjectUID(ctx, *grant.ProjectID)
	if err != nil {
		return grant, err
	}
	if !db.ProjectAttributionVisible(ctx, projectUID) {
		return grant, db.ErrNotFound
	}
	raw, found, err := p.Backend.Meta(ctx, db.RelayResetMetadataPrefix+projectUID+"."+grant.RelayBindingUID)
	if err != nil || !found {
		return grant, db.ErrFederationIngestValidation
	}
	var checkpoint db.RelayResetCheckpoint
	if err := json.Unmarshal([]byte(raw), &checkpoint, json.RejectUnknownMembers(true)); err != nil {
		return grant, err
	}
	if checkpoint.Translation.Authority.Epoch != requested {
		return grant, db.ErrFederationIngestValidation
	}
	pin, err := p.Backend.RootPin(ctx, projectUID, checkpoint.Manifest.KeyID)
	if err != nil {
		return grant, err
	}
	authority := db.RelayHopAuthority{BindingUID: grant.RelayBindingUID, ProjectUID: projectUID, AuthorityUID: pin.AuthorityUID, SenderInstanceUID: p.InstanceUID, ReceiverInstanceUID: grant.SpokeInstanceUID, Epoch: requested}
	if err := db.ValidateRelayResetTranslation(authority, checkpoint.Manifest, checkpoint.Translation); err != nil {
		return grant, err
	}
	if err := db.VerifyRootResetManifest(pin, checkpoint.Manifest, checkpoint.Snapshot); err != nil {
		return grant, err
	}
	// Writes committed after preparation remain owed. Reoffer them in the new
	// namespace; leave old emitted records untouched rather than fabricating ACKs.
	// Event and artifact rows a forwarded root reset superseded are history:
	// the checkpoint already carries the root's state for them, so they are
	// never reoffered. Receipts stay owed and follow the grant.
	superseded, recorded, err := p.SupersededDeliveries(ctx, projectUID, grant.RelayBindingUID)
	if err != nil {
		return grant, err
	}
	boundary := superseded.BoundaryFor(db.RelayStreamEvent, grant.RelayResetEpoch, requested)
	rawEnvelopes, err := p.Backend.RelayUnacknowledgedEnvelopes(ctx, grant.RelayBindingUID, grant.RelayResetEpoch, db.RelayStreamReceipt, boundary)
	if err != nil {
		return grant, err
	}
	retained := make([]db.RelayEnvelope, 0, len(rawEnvelopes))
	for _, bytes := range rawEnvelopes {
		var envelope db.RelayEnvelope
		if err := json.Unmarshal([]byte(bytes), &envelope, json.RejectUnknownMembers(true)); err != nil {
			return grant, err
		}
		retained = append(retained, envelope)
	}
	if err := p.Backend.SetRelayGrantEpoch(ctx, grant.ID, requested); err != nil {
		return grant, err
	}
	// The record served its purpose once the superseded epoch is left behind.
	if recorded && superseded.Epoch == grant.RelayResetEpoch {
		if err := p.Backend.DeleteMeta(ctx, db.RelayResetSupersededMetadataKey(projectUID, grant.RelayBindingUID)); err != nil {
			return grant, err
		}
	}
	if err := p.Backend.DeleteMeta(ctx, RelayResetBootstrapMetadataKey(projectUID, grant.RelayBindingUID)); err != nil {
		return grant, err
	}
	grant.RelayResetEpoch = requested
	for _, envelope := range retained {
		queueCtx := WithRelayArtifactSourceUID(WithRelayForwardPath(ctx, envelope.Path), envelope.SourceUID)
		body := RelayQueuedBody{ProjectID: *grant.ProjectID, ProjectUID: projectUID, Stream: envelope.Stream, SourceUID: envelope.SourceUID, SourceHash: envelope.SourceHash, Body: envelope.Body, Grant: grant}
		if err := p.Backend.QueueRelayBody(queueCtx, body); err != nil {
			return grant, err
		}
	}
	return grant, nil
}
