package db

import (
	"context"
)

// FederationPulledEventUIDsKey is the context key of
// WithFederationPulledEventUIDs.
type FederationPulledEventUIDsKey struct{}

// WithFederationPulledEventUIDs limits apply-time invalidation to newly pulled
// events or an unfinished pull's recovery. Acknowledged history stays silent.
func WithFederationPulledEventUIDs(ctx context.Context, uids []string) context.Context {
	return context.WithValue(ctx, FederationPulledEventUIDsKey{}, uids)
}
