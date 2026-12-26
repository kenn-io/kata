package db

import (
	"context"
)

// RequireRelayCheckpointFeatures checks the exact snapshot being disclosed,
// including an older retained checkpoint after current state was replaced,
// inside the transaction that prepared it so a refusal leaves no reset behind.
func RequireRelayCheckpointFeatures(ctx context.Context, snapshot RootResetSnapshot) error {
	supported, peer := RelayPeerSupport(ctx)
	if !peer {
		return nil
	}
	var required string
	err := EachResetSourceEvent(snapshot, func(event RemoteEvent) error {
		features, err := relayPayloadFeatures(event.Type, string(event.Payload))
		required = MergeEventFeatures(required, features)
		return err
	})
	if err != nil {
		return err
	}
	return RequireEventFeatures(supported, required)
}
