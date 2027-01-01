package db

import "context"

// FederationRecurrenceMetadataPrefix starts the meta keys that hold saved repeat links.
const FederationRecurrenceMetadataPrefix = "federation_recurrence."

// FederationBaselineCompletion identifies the replay boundary that a pull pass
// or idle held poll finished reading so only a matching pull can finalize
// saved reset import mappings.
type FederationBaselineCompletion struct {
	ReplayHorizonEventID int64
	ExpectedCursor       int64
	RequireCursorMatch   bool
}

type federationBaselineCompleteKey struct{}

// WithFederationBaselineComplete marks a pull cursor advance or idle held poll
// that reached the end of the hub's current feed for completion's replay
// horizon, allowing unmatched reset-saved import mappings to be discarded
// atomically when the binding still matches.
func WithFederationBaselineComplete(ctx context.Context, completion FederationBaselineCompletion) context.Context {
	return context.WithValue(ctx, federationBaselineCompleteKey{}, completion)
}

// FederationBaselineComplete returns the replay completion boundary attached
// to ctx, if any.
func FederationBaselineComplete(ctx context.Context) (FederationBaselineCompletion, bool) {
	completion, ok := ctx.Value(federationBaselineCompleteKey{}).(FederationBaselineCompletion)
	return completion, ok
}
