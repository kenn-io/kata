package db

import "context"

type mutationRequestKey struct{}

// WithMutationRequest marks ctx as serving a request that changes state.
// SQLite answers that request's lookups on connections that requests which
// only read can't hold.
func WithMutationRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, mutationRequestKey{}, true)
}

// IsMutationRequest reports whether ctx came from WithMutationRequest.
func IsMutationRequest(ctx context.Context) bool {
	return ctx.Value(mutationRequestKey{}) != nil
}
