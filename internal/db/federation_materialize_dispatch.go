package db

import "context"

// MaterializeFederatedEvents uses scoped materialization when supported, or
// rebuilds the project. Pass nil as scoped to force a full rebuild.
func MaterializeFederatedEvents(ctx context.Context, scoped any, full interface {
	MaterializeFederatedProject(context.Context, int64) error
}, projectID int64, eventUIDs []string) error {
	if incremental, ok := scoped.(interface {
		MaterializeFederatedEvents(context.Context, int64, []string) error
	}); ok {
		return incremental.MaterializeFederatedEvents(ctx, projectID, eventUIDs)
	}
	return full.MaterializeFederatedProject(ctx, projectID)
}
