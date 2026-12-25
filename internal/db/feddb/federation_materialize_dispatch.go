package feddb

import "context"

// MaterializeFederatedEvents uses scoped materialization when supported, or
// rebuilds the project.
func MaterializeFederatedEvents(ctx context.Context, store interface {
	MaterializeFederatedProject(context.Context, int64) error
}, projectID int64, eventUIDs []string) error {
	if incremental, ok := store.(interface {
		MaterializeFederatedEvents(context.Context, int64, []string) error
	}); ok {
		return incremental.MaterializeFederatedEvents(ctx, projectID, eventUIDs)
	}
	return store.MaterializeFederatedProject(ctx, projectID)
}
