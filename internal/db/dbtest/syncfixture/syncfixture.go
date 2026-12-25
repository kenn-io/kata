// Package syncfixture provides helpers for synthetic issue sync tests.
package syncfixture

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// SingleIssueSyncBinding finds the sole binding in a synthetic test project.
func SingleIssueSyncBinding(ctx context.Context, store db.Storage, projectID int64) (db.IssueSyncBinding, error) {
	var id int64
	for binding, err := range store.ExportIssueSyncBindings(ctx, db.ExportFilter{ProjectID: &projectID, IncludeDeleted: true}) {
		if err != nil {
			return db.IssueSyncBinding{}, err
		}
		if id != 0 {
			return db.IssueSyncBinding{}, fmt.Errorf("test project has multiple issue sync bindings")
		}
		id = binding.ID
	}
	if id == 0 {
		return db.IssueSyncBinding{}, db.ErrNotFound
	}
	return store.IssueSyncBindingByID(ctx, id)
}

// SingleIssueSyncStatus finds the status of the sole binding in a synthetic test project.
func SingleIssueSyncStatus(ctx context.Context, store db.Storage, projectID int64) (db.IssueSyncStatus, error) {
	binding, err := SingleIssueSyncBinding(ctx, store, projectID)
	if err != nil {
		return db.IssueSyncStatus{}, err
	}
	return store.IssueSyncStatusByBinding(ctx, binding.ID)
}

// DisableSingleIssueSyncBinding disables the sole binding in a synthetic test project.
func DisableSingleIssueSyncBinding(ctx context.Context, store db.Storage, projectID int64) (db.IssueSyncBinding, error) {
	binding, err := SingleIssueSyncBinding(ctx, store, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return db.IssueSyncBinding{}, db.ErrIssueSyncNotEnabled
	}
	if err != nil {
		return db.IssueSyncBinding{}, err
	}
	return store.DisableIssueSyncBindingByID(ctx, binding.ID)
}
