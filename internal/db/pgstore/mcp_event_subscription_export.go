package pgstore

import (
	"context"
	"iter"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/mcpevent"
)

// ExportMCPEventSubscriptions streams subscriptions for a full backup.
func (s *Store) ExportMCPEventSubscriptions(ctx context.Context, filter db.ExportFilter) iter.Seq2[db.MCPEventSubscriptionExport, error] {
	return mcpevent.ExportMCPEventSubscriptionsSQL(ctx, s.exportQueryContext, filter)
}
