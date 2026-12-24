package db

import "context"

type federationProjectionWakeKey struct{}

// WithFederationProjectionWake installs an internal notification for committed
// federation projection changes. It is independent of durable event delivery.
func WithFederationProjectionWake(ctx context.Context, wake func()) context.Context {
	return context.WithValue(ctx, federationProjectionWakeKey{}, wake)
}

// WakeFederationProjection asks local readers to recheck after a commit.
func WakeFederationProjection(ctx context.Context) {
	if wake, ok := ctx.Value(federationProjectionWakeKey{}).(func()); ok && wake != nil {
		wake()
	}
}

// MaterializeFederatedEvents uses scoped materialization when supported, or
// rebuilds the project.
func MaterializeFederatedEvents(ctx context.Context, store interface {
	MaterializeFederatedProject(context.Context, int64) error
}, projectID int64, eventUIDs []string) error {
	var err error
	if incremental, ok := store.(interface {
		MaterializeFederatedEvents(context.Context, int64, []string) error
	}); ok {
		err = incremental.MaterializeFederatedEvents(ctx, projectID, eventUIDs)
	} else {
		err = store.MaterializeFederatedProject(ctx, projectID)
	}
	if err == nil {
		WakeFederationProjection(ctx)
	}
	return err
}
