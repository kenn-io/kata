package dbtest

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkImportUnchangedMapping(t *testing.T, store db.Storage, backend Backend) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "import-mapping")
	require.NoError(t, err)
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "example", Actor: "importer", Items: []db.ImportItem{
		{ExternalID: "a", Title: "A", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
		{ExternalID: "b", Title: "B", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
	}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "a")
	require.NoError(t, err)
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET imported_at = '2000-01-01T00:00:00.000Z' WHERE id = $1`, mapping.ID)
	require.NoError(t, err)
	batch.ReconcileLinkTypesForUnchanged = map[string]bool{"blocks": true}
	batch.ReconcileLabelsForUnchanged = map[string][]string{"a": {"example"}}
	batch.Items[0].Comments = []db.ImportComment{{ExternalID: "c", Author: "alice", Body: "comment", CreatedAt: at}}
	batch.Items[0].Labels = []string{"example"}
	batch.Items[0].Links = []db.ImportLink{{Type: "blocks", TargetExternalID: "b"}}
	result, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Comments)
	require.Equal(t, 1, result.Links)
	labels, err := store.LabelsByIssue(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Contains(t, importLabelNames(labels), "example")
	mapping, err = store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "a")
	require.NoError(t, err)
	require.Equal(t, 2000, mapping.ImportedAt.Year())

	count, remove, err := backend.InstallImportMappingUpdateCounter(ctx, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remove()) })
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	for _, objectType := range []string{"issue", "label"} {
		updates, err := count(ctx, objectType)
		require.NoError(t, err)
		require.Zero(t, updates, "unchanged %s mappings", objectType)
	}

	batch.Items[0].UpdatedAt = at.Add(time.Nanosecond)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err = store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "a")
	require.NoError(t, err)
	require.NotNil(t, mapping.SourceUpdatedAt)
	require.True(t, mapping.SourceUpdatedAt.Equal(batch.Items[0].UpdatedAt))
	require.NotEqual(t, 2000, mapping.ImportedAt.Year())
	for _, objectType := range []string{"issue", "label"} {
		updates, err := count(ctx, objectType)
		require.NoError(t, err)
		require.Equal(t, int64(1), updates, "changed %s mapping", objectType)
	}
	return nil
}
