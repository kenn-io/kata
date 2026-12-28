package feddb

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// RootAttributionOwner reports whether the request carries admitted daemon-owner authority.
func RootAttributionOwner(ctx context.Context) bool {
	value, _ := ctx.Value(db.RootAttributionContextKey{}).(db.RootAttributionContext)
	return value.Owner
}

// ApplyRootAttributionFence locks the policy epoch before domain/event writes,
// preserving lock order with policy administration. The exact project is checked
// again when the event is signed, inside this same transaction.
func ApplyRootAttributionFence(ctx context.Context, store db.ProjectAccessStorage, tx db.Transaction) error {
	_, actor, ok := db.RootAttributionFromContext(ctx)
	if !ok {
		return nil
	}
	if RootAttributionOwner(ctx) {
		// An empty target list takes the policy epoch lock without imposing team
		// membership on the owner. It does not remove any other transaction fence.
		ctx = db.WithUnrestrictedProjectWrites(ctx)
	}
	return store.ProjectAccessTransactionFence(actor, nil)(ctx, tx)
}
