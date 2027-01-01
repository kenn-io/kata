package db

import (
	"context"
	"errors"
)

// FederationRecurrenceMetadataPrefix starts the meta keys that hold saved repeat links.
const FederationRecurrenceMetadataPrefix = "federation_recurrence."

// ErrFederationReplayHorizonChanged reports that a newer reset changed the
// binding's replay horizon or cleared a pull's applied events while that pull
// was in flight.
var ErrFederationReplayHorizonChanged = errors.New("federation replay horizon changed during pull")

// FederationBaselineCompletion identifies the replay boundary that a pull pass
// or idle held poll finished reading so only a matching pull can finalize
// saved reset import mappings.
type FederationBaselineCompletion struct {
	ReplayHorizonEventID int64
	ExpectedCursor       int64
	LastEventUID         string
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

type federationExpectedReplayHorizonKey struct{}

// WithFederationExpectedReplayHorizon attaches the binding's replay horizon
// observed by a pull so InsertRemoteEvents and AdvanceFederationPullCursor can
// reject stale overlapping pulls atomically inside the write transaction.
func WithFederationExpectedReplayHorizon(ctx context.Context, horizon int64) context.Context {
	return context.WithValue(ctx, federationExpectedReplayHorizonKey{}, horizon)
}

// FederationExpectedReplayHorizon returns the replay horizon guard attached to
// ctx, if any.
func FederationExpectedReplayHorizon(ctx context.Context) (int64, bool) {
	horizon, ok := ctx.Value(federationExpectedReplayHorizonKey{}).(int64)
	return horizon, ok
}
