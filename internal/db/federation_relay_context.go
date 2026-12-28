package db

import (
	"context"
)

// RelayConnectTarget identifies the upstream hub selected by an in-progress
// bridge connect call so CheckRelayProjectLinks can recognize links to sibling
// spokes already bound to that same root hub.
type RelayConnectTarget struct {
	HubURL              string
	UpstreamInstanceUID string
}

// RelayConnectTargetKey is the context key of WithRelayConnectTarget.
type RelayConnectTargetKey struct{}

// WithRelayConnectTarget attaches the selected bridge connect target to ctx.
func WithRelayConnectTarget(ctx context.Context, target RelayConnectTarget) context.Context {
	return context.WithValue(ctx, RelayConnectTargetKey{}, target)
}
