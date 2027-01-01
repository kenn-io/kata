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

// FederationReplayGuard identifies the replay horizon and reset generation a
// pull started under so InsertRemoteEvents and AdvanceFederationPullCursor
// reject stale overlapping pulls atomically inside the write transaction.
type FederationReplayGuard struct {
	ReplayHorizonEventID int64
	ReplayGeneration     int64
}

// FederationBaselineCompletion identifies the replay boundary that a pull pass
// or idle held poll finished reading so only a matching pull can finalize
// saved reset import mappings.
type FederationBaselineCompletion struct {
	ReplayHorizonEventID int64
	ReplayGeneration     int64
	ExpectedCursor       int64
	RequireCursorMatch   bool
}

type federationBaselineCompleteKey struct{}

// WithFederationBaselineComplete marks a pull cursor advance or idle held poll
// that reached the end of the hub's current feed for completion's replay
// horizon and generation, allowing unmatched reset-saved import mappings to be
// discarded atomically when the binding still matches.
func WithFederationBaselineComplete(ctx context.Context, completion FederationBaselineCompletion) context.Context {
	return context.WithValue(ctx, federationBaselineCompleteKey{}, completion)
}

// FederationBaselineComplete returns the replay completion boundary attached
// to ctx, if any.
func FederationBaselineComplete(ctx context.Context) (FederationBaselineCompletion, bool) {
	completion, ok := ctx.Value(federationBaselineCompleteKey{}).(FederationBaselineCompletion)
	return completion, ok
}

type federationReplayGuardKey struct{}

// WithFederationReplayGuard attaches the binding's replay horizon and reset
// generation observed by a pull so InsertRemoteEvents and
// AdvanceFederationPullCursor reject stale overlapping pulls atomically.
func WithFederationReplayGuard(ctx context.Context, guard FederationReplayGuard) context.Context {
	return context.WithValue(ctx, federationReplayGuardKey{}, guard)
}

// FederationReplayGuardFromContext returns the replay guard attached to ctx,
// if any.
func FederationReplayGuardFromContext(ctx context.Context) (FederationReplayGuard, bool) {
	guard, ok := ctx.Value(federationReplayGuardKey{}).(FederationReplayGuard)
	return guard, ok
}
