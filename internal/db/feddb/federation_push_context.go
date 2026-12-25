package feddb

import "context"

type federationPushThroughKey struct{}

// WithFederationPushThrough limits an interactive push to the batch covering id.
func WithFederationPushThrough(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, federationPushThroughKey{}, id)
}

// FederationPushThrough returns the interactive push boundary, or zero for a full sync.
func FederationPushThrough(ctx context.Context) int64 {
	id, _ := ctx.Value(federationPushThroughKey{}).(int64)
	return id
}
