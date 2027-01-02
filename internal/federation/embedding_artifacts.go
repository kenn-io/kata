package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/pkg/client/generated"
)

// relayArtifactBatchLimit is the manifest offers one artifact batch carries.
const relayArtifactBatchLimit = 32

// Artifact exchange follows both directions of ordinary content delivery.
// Staging can leave this independent stream pending until a later content sync.
func syncRelayArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	if err := syncRelayPushArtifacts(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn); err != nil {
		return err
	}
	return syncRelayPullArtifacts(ctx, store, binding, remoteProjectID, client, hasCursors, validateLease, turn)
}

func syncRelayPushArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	return syncRelayPushArtifactsForEpoch(ctx, store, binding, remoteProjectID, client, binding.RelayConfig.ResetEpoch, hasCursors, validateLease, turn)
}

func syncRelayPushArtifactsForEpoch(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, epoch int64, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	downloader, ok := store.(db.RelayArtifactStorage)
	if !ok {
		return db.ErrTransactionFinalizationFailed
	}
	c := binding.RelayConfig
	currentEpoch := epoch == c.ResetEpoch
	pendingCtx := ctx
	if !currentEpoch {
		pendingCtx = db.WithRelayRequestedEpoch(ctx, epoch)
	}
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		pending, err := store.PendingRelayDeliveries(pendingCtx, c.BindingUID, db.RelayStreamArtifact, relayArtifactBatchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		acked, err := store.RelayAcknowledgedThrough(ctx, c.BindingUID, epoch, db.RelayStreamArtifact)
		if err != nil {
			return err
		}
		after := min(acked, pending[0].Sequence-1)
		pending, err = nextRelayPushBatchEnvelopes(db.RelayStreamArtifact, after, pending)
		if err != nil {
			return err
		}
		batch := db.RelayBatch{Stream: db.RelayStreamArtifact, After: after, Envelopes: pending}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
		if err != nil {
			if currentEpoch && !hasCursors {
				if status, ok := errors.AsType[*HubStatusError](err); ok && status.StatusCode == http.StatusBadRequest {
					if _, body, parsed := api.ParsePrefixedErrorEnvelope(status.Body); parsed && body.Code == "relay_invalid" {
						if _, recErr := recoverRelaySpokeBehindHub(ctx, store, binding, remoteProjectID, client, db.RelayResetInstallOptions{PreserveLocal: true}, validateLease); recErr != nil {
							return recErr
						}
						return errRelayRecoveredNewEpoch
					}
				}
			}
			return err
		}
		if len(accepted.MissingDigests) > 0 {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			artifacts, err := downloader.RelayArtifactPayloads(ctx, c.BindingUID, epoch, accepted.MissingDigests)
			if err != nil {
				return err
			}
			batch.Envelopes, batch.Artifacts, err = nextRelayArtifactPushBatch(after, pending, artifacts)
			if err != nil {
				return err
			}
			if len(batch.Artifacts) > 0 {
				accepted, err = client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
				if err != nil {
					return err
				}
			}
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if accepted.Through > 0 && accepted.Digest != "" {
			if err := store.AckRelayDeliveries(ctx, c.BindingUID, epoch, db.RelayStreamArtifact, accepted.Through, accepted.Digest); err != nil {
				if currentEpoch {
					local, cErr := store.RelayBindingCursorState(ctx, c.BindingUID, epoch)
					if cErr != nil {
						return cErr
					}
					behind := accepted.Through > local.ArtifactEmitted
					if !behind && accepted.Digest != "" {
						localDigest, found, dErr := store.RelayOutboxDigestAt(ctx, c.BindingUID, db.RelayStreamArtifact, epoch, accepted.Through)
						if dErr != nil {
							return dErr
						}
						if !found || localDigest != accepted.Digest {
							behind = true
						}
					}
					if behind {
						if _, recErr := recoverRelaySpokeBehindHub(ctx, store, binding, remoteProjectID, client, db.RelayResetInstallOptions{PreserveLocal: true}, validateLease); recErr != nil {
							return recErr
						}
						return errRelayRecoveredNewEpoch
					}
				}
				return err
			}
		}
		if accepted.Through < batch.Envelopes[len(batch.Envelopes)-1].Sequence {
			break
		}
		if turn.spent(batches) {
			break
		}
	}
	return nil
}

// nextRelayArtifactPushBatch trims a relay artifact upload batch to the longest
// non-empty envelope prefix (and matching artifact payloads) whose wire JSON
// request body fits within relayPushBatchBodyBytes. An oversized first envelope
// and its payload go alone.
func nextRelayArtifactPushBatch(after int64, envelopes []db.RelayEnvelope, artifacts []embedding.EmbeddingArtifact) ([]db.RelayEnvelope, []embedding.EmbeddingArtifact, error) {
	if len(envelopes) <= 1 {
		return envelopes, artifacts, nil
	}
	byDigest := make(map[string]embedding.EmbeddingArtifact, len(artifacts))
	for _, artifact := range artifacts {
		byDigest[artifact.Digest] = artifact
	}
	overhead, err := relayWireBatchOverhead(db.RelayStreamArtifact, after)
	if err != nil {
		return nil, nil, err
	}
	artifactsFieldOverhead, err := relayWireArtifactsFieldOverhead(db.RelayStreamArtifact, after, overhead)
	if err != nil {
		return nil, nil, err
	}
	size := overhead
	var selectedArtifacts []embedding.EmbeddingArtifact
	seenDigest := make(map[string]bool, len(artifacts))
	for i, envelope := range envelopes {
		envSize, err := relayWireEnvelopeSize(envelope)
		if err != nil {
			return nil, nil, err
		}
		stepSize := envSize
		if i > 0 {
			stepSize++
		}
		var addedArtifact *embedding.EmbeddingArtifact
		if artifact, ok := byDigest[envelope.SourceHash]; ok && !seenDigest[envelope.SourceHash] {
			artSize, err := relayWireArtifactSize(artifact)
			if err != nil {
				return nil, nil, err
			}
			if len(selectedArtifacts) == 0 {
				stepSize += artifactsFieldOverhead
			} else {
				stepSize++
			}
			stepSize += artSize
			addedArtifact = &artifact
		}
		if size+stepSize > relayPushBatchBodyBytes && i > 0 {
			return envelopes[:i], selectedArtifacts, nil
		}
		size += stepSize
		if addedArtifact != nil {
			seenDigest[addedArtifact.Digest] = true
			selectedArtifacts = append(selectedArtifacts, *addedArtifact)
		}
	}
	return envelopes, selectedArtifacts, nil
}

func relayWireArtifactsFieldOverhead(stream string, after int64, baseOverhead int) (int, error) {
	placeholder := generated.EmbeddingArtifact{}
	elemRaw, err := marshalRelayWireJSON(placeholder)
	if err != nil {
		return 0, fmt.Errorf("marshal relay artifact placeholder for size check: %w", err)
	}
	batchRaw, err := marshalRelayWireJSON(generated.AcceptRelayDeliveriesBody{
		Stream:    stream,
		After:     after,
		Envelopes: []generated.RelayEnvelope{},
		Artifacts: []generated.EmbeddingArtifact{placeholder},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal relay artifact batch overhead for size check: %w", err)
	}
	return len(batchRaw) - baseOverhead - len(elemRaw), nil
}

func relayWireArtifactSize(artifact embedding.EmbeddingArtifact) (int, error) {
	encoded, err := marshalRelayWireJSON(artifact)
	if err != nil {
		return 0, fmt.Errorf("encode wire relay artifact payload for size check: %w", err)
	}
	return len(encoded), nil
}

// Sixteen digests keep a typical download URL below 2,048 bytes.
const relayArtifactPullLimit = 16

func syncRelayPullArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, hasCursors bool, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	if _, ok := store.(db.RelayArtifactStorage); !ok {
		return db.ErrTransactionFinalizationFailed
	}
	c := binding.RelayConfig
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		batch, err := client.OfferRelayDeliveries(ctx, remoteProjectID, db.RelayStreamArtifact, relayArtifactPullLimit, c.ResetEpoch)
		if err != nil {
			return err
		}
		if batch.Stream != db.RelayStreamArtifact || len(batch.Artifacts) != 0 {
			return db.ErrFederationIngestValidation
		}
		if len(batch.Envelopes) == 0 {
			clearPendingArtifactWait(c.BindingUID)
			break
		}
		batch.AfterAuthoritative = hasCursors
		accepted, err := store.AcceptRelayDeliveries(ctx, c.BindingUID, batch)
		if err != nil {
			return err
		}
		if len(accepted.MissingDigests) > 0 {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			payloads, err := client.DownloadRelayArtifacts(ctx, remoteProjectID, c.ResetEpoch, accepted.MissingDigests)
			if err != nil {
				return err
			}
			batch.Artifacts = payloads.Artifacts
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			accepted, err = store.AcceptRelayDeliveries(ctx, c.BindingUID, batch)
			if err != nil {
				return err
			}
		}
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		if accepted.Through > 0 && accepted.Digest != "" {
			if err := client.AckRelayDeliveries(ctx, remoteProjectID, c.ResetEpoch, db.RelayStreamArtifact, capRelayBatchAck(batch, accepted)); err != nil {
				return err
			}
		}
		if accepted.Through < batch.Envelopes[len(batch.Envelopes)-1].Sequence {
			break
		}
		if turn.spent(batches) {
			break
		}
	}
	return nil
}
