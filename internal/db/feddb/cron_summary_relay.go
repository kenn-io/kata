package feddb

import (
	"context"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// RelayEnvelopeRequiredFeatures classifies gated cron evidence in the
// original source bytes, verified by the owning relay source codec.
func RelayEnvelopeRequiredFeatures(envelope db.RelayEnvelope) (string, error) {
	if envelope.Stream != db.RelayStreamEvent {
		return "", nil
	}
	source, err := db.DecodeRelaySourceEvent(envelope.Body)
	if err != nil {
		return "", err
	}
	if source.Type != "cron.run.observed" && source.Type != "cron.run.snapshot" && !db.WorkflowDefinitionEvent(source.Type) {
		return "", nil
	}
	return PayloadRequiredFeatures(source.Type, string(source.Payload))
}

func filterRelayGatedFeatures(required string) string {
	var gated string
	for _, feature := range []string{CronRunSummaryV2Feature, CronWorkflowArgvEventFeature} {
		if slices.Contains(strings.Split(required, ","), feature) {
			gated = MergeEventFeatures(gated, feature)
		}
	}
	return gated
}

// RequireRelayEnvelopeFeatures checks retained delivery bytes before emission.
func RequireRelayEnvelopeFeatures(ctx context.Context, envelope db.RelayEnvelope) error {
	supported, peer := relayPeerSupport(ctx)
	if !peer || (RequireEventFeatures(supported, CronRunSummaryV2Feature) == nil && RequireEventFeatures(supported, CronWorkflowArgvEventFeature) == nil) {
		return nil
	}
	required, err := RelayEnvelopeRequiredFeatures(envelope)
	if err != nil {
		return err
	}
	return RequireEventFeatures(supported, filterRelayGatedFeatures(required))
}

// RequireRelayCheckpointFeatures checks the exact snapshot being disclosed,
// including an older retained checkpoint after current state was replaced,
// inside the transaction that prepared it so a refusal leaves no reset behind.
func RequireRelayCheckpointFeatures(ctx context.Context, snapshot db.RootResetSnapshot) error {
	supported, peer := relayPeerSupport(ctx)
	if !peer {
		return nil
	}
	var required string
	err := eachResetSourceEvent(snapshot, func(event db.RemoteEvent) error {
		features, err := relayPayloadFeatures(event.Type, string(event.Payload))
		required = MergeEventFeatures(required, features)
		return err
	})
	if err != nil {
		return err
	}
	return RequireEventFeatures(supported, required)
}
