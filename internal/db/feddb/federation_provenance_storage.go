package feddb

import (
	"context"
	"iter"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// AttributionStorage keeps proofs separately from compactable source history.
// Callers must use authenticated enrollment IDs, never caller-supplied actors.
type AttributionStorage interface {
	RotateRootAuthority(context.Context, db.RootKeyTransition) error
	RootKeyTransitions(context.Context, string) ([]db.RootKeyTransition, error)
	PinRootAuthority(context.Context, db.RootKeyPin) error
	RootAuthority(context.Context, string) (db.RootKeyPin, error)
	RecordRootAttribution(context.Context, int64, db.RemoteEvent, db.RootAttributionSigner) (db.AttributionReceipt, error)
	ApplyUpstreamAttribution(context.Context, db.RootKeyPin, db.AttributionReceipt) error
	EntityAttribution(context.Context, string, string, string) (db.AttributionReceipt, error)
	AttributionReceiptsAfter(context.Context, string, int64, int64, int) ([]db.AttributionReceipt, error)
	ExportAttribution(context.Context, db.ExportFilter) iter.Seq2[db.ImportRecord, error]
}

// ProjectAttributionVisible intersects the native request grant before queries.
func ProjectAttributionVisible(ctx context.Context, projectUID string) bool {
	allowed, restricted := db.AuthorizedProjects(ctx)
	return !restricted || slices.Contains(allowed, projectUID)
}
