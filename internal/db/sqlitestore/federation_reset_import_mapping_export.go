package sqlitestore

import (
	"context"
	"iter"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// ExportFederationResetImportMappings streams saved mid-reset import mappings
// for a full backup.
func (d *Store) ExportFederationResetImportMappings(ctx context.Context, filter db.ExportFilter) iter.Seq2[db.FederationResetImportMappingExport, error] {
	return feddb.ExportFederationResetImportMappingsSQL(ctx, d.readQ.QueryContext, filter)
}
