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
	return db.PayloadRequiredFeatures(source.Type, string(source.Payload))
}

func filterRelayGatedFeatures(required string) string {
	var gated string
	for _, feature := range []string{db.CronRunSummaryV2Feature, db.CronWorkflowArgvEventFeature} {
		if slices.Contains(strings.Split(required, ","), feature) {
			gated = db.MergeEventFeatures(gated, feature)
		}
	}
	return gated
}

// RequireRelayEnvelopeFeatures checks retained delivery bytes before emission.
func RequireRelayEnvelopeFeatures(ctx context.Context, envelope db.RelayEnvelope) error {
	supported, peer := db.RelayPeerSupport(ctx)
	if !peer || (db.RequireEventFeatures(supported, db.CronRunSummaryV2Feature) == nil && db.RequireEventFeatures(supported, db.CronWorkflowArgvEventFeature) == nil) {
		return nil
	}
	required, err := RelayEnvelopeRequiredFeatures(envelope)
	if err != nil {
		return err
	}
	return db.RequireEventFeatures(supported, filterRelayGatedFeatures(required))
}
