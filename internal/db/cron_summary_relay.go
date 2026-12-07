package db

import (
	"context"
)

// RelayEnvelopeRequiredFeatures classifies structured run evidence in the
// original source bytes, verified by the owning relay source codec.
func RelayEnvelopeRequiredFeatures(envelope RelayEnvelope) (string, error) {
	if envelope.Stream != RelayStreamEvent {
		return "", nil
	}
	source, err := DecodeRelaySourceEvent(envelope.Body)
	if err != nil {
		return "", err
	}
	if source.Type != "cron.run.observed" && source.Type != "cron.run.snapshot" {
		return "", nil
	}
	return PayloadRequiredFeatures(source.Type, string(source.Payload))
}

// RequireRelayEnvelopeFeatures checks retained delivery bytes before emission.
func RequireRelayEnvelopeFeatures(ctx context.Context, envelope RelayEnvelope) error {
	if !relayLacksFeature(ctx, CronRunSummaryV2Feature) {
		return nil
	}
	required, err := RelayEnvelopeRequiredFeatures(envelope)
	if err != nil {
		return err
	}
	if RequireEventFeatures(required, CronRunSummaryV2Feature) == nil {
		return RequireEventFeatures("", CronRunSummaryV2Feature)
	}
	return nil
}

// RequireRelayCheckpointFeatures checks the exact snapshot being disclosed,
// including an older retained checkpoint after current state was replaced,
// inside the transaction that prepared it so a refusal leaves no reset behind.
// Held workflow history refuses every peer, as the project gate does.
func RequireRelayCheckpointFeatures(ctx context.Context, snapshot RootResetSnapshot) error {
	supported, peer := relayPeerSupport(ctx)
	if !peer {
		return nil
	}
	var required string
	err := eachResetSourceEvent(snapshot, func(event RemoteEvent) error {
		if _, err := classifyRetainedWorkflow(event.Type, string(event.Payload)); err != nil {
			return err
		}
		features, err := relayPayloadFeatures(event.Type, string(event.Payload))
		required = MergeEventFeatures(required, features)
		return err
	})
	if err != nil {
		return err
	}
	return RequireEventFeatures(supported, required)
}
