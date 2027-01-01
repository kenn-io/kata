package federation

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

// relayArtifactBatchLimit is the manifest offers one artifact batch carries.
const relayArtifactBatchLimit = 32

// Artifact exchange follows both directions of ordinary content delivery.
// Staging can leave this independent stream pending until a later content sync.
func syncRelayArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	if err := syncRelayPushArtifacts(ctx, store, binding, remoteProjectID, client, validateLease, turn); err != nil {
		return err
	}
	return syncRelayPullArtifacts(ctx, store, binding, remoteProjectID, client, validateLease, turn)
}

func syncRelayPushArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, validateLease func(context.Context) error, turn *relaySyncTurn) error {
	downloader, ok := store.(db.RelayArtifactStorage)
	if !ok {
		return db.ErrTransactionFinalizationFailed
	}
	c := binding.RelayConfig
	for batches := 1; ; batches++ {
		if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
			return err
		}
		pending, err := store.PendingRelayDeliveries(ctx, c.BindingUID, db.RelayStreamArtifact, relayArtifactBatchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			break
		}
		pending, err = nextRelayPushBatchEnvelopes(db.RelayStreamArtifact, 0, pending)
		if err != nil {
			return err
		}
		batch := db.RelayBatch{Stream: db.RelayStreamArtifact, Envelopes: pending}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, batch)
		if err != nil {
			return err
		}
		if len(accepted.MissingDigests) > 0 {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			artifacts, err := downloader.RelayArtifactPayloads(ctx, c.BindingUID, c.ResetEpoch, accepted.MissingDigests)
			if err != nil {
				return err
			}
			batch.Envelopes, batch.Artifacts, err = nextRelayArtifactPushBatch(pending, artifacts)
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
		if accepted.Through > 0 {
			if err := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamArtifact, accepted.Through, accepted.Digest); err != nil {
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
// non-empty envelope prefix (and matching artifact payloads) that fits within
// relayPushBatchBodyBytes. An oversized first envelope and its payload go alone.
func nextRelayArtifactPushBatch(envelopes []db.RelayEnvelope, artifacts []embedding.EmbeddingArtifact) ([]db.RelayEnvelope, []embedding.EmbeddingArtifact, error) {
	if len(envelopes) <= 1 {
		return envelopes, artifacts, nil
	}
	byDigest := make(map[string]embedding.EmbeddingArtifact, len(artifacts))
	for _, artifact := range artifacts {
		byDigest[artifact.Digest] = artifact
	}
	overhead, err := json.Marshal(db.RelayBatch{
		Stream:    db.RelayStreamArtifact,
		Envelopes: []db.RelayEnvelope{},
		Artifacts: []embedding.EmbeddingArtifact{},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal relay artifact batch for size check: %w", err)
	}
	size := len(overhead)
	var selectedArtifacts []embedding.EmbeddingArtifact
	seenDigest := make(map[string]bool, len(artifacts))
	for i, envelope := range envelopes {
		encodedEnv, err := json.Marshal(envelope)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal relay artifact envelope for size check: %w", err)
		}
		stepSize := len(encodedEnv)
		if i > 0 {
			stepSize++
		}
		var addedArtifact *embedding.EmbeddingArtifact
		if artifact, ok := byDigest[envelope.SourceHash]; ok && !seenDigest[envelope.SourceHash] {
			encodedArt, err := json.Marshal(artifact)
			if err != nil {
				return nil, nil, fmt.Errorf("marshal relay artifact payload for size check: %w", err)
			}
			stepSize += len(encodedArt)
			if len(selectedArtifacts) > 0 {
				stepSize++
			}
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

// Sixteen digests keep a typical download URL below 2,048 bytes.
const relayArtifactPullLimit = 16

func syncRelayPullArtifacts(ctx context.Context, store db.Storage, binding db.FederationBinding, remoteProjectID int64, client *Client, validateLease func(context.Context) error, turn *relaySyncTurn) error {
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
		if accepted.Through > 0 {
			if err := client.AckRelayDeliveries(ctx, remoteProjectID, c.ResetEpoch, db.RelayStreamArtifact, accepted); err != nil {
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
