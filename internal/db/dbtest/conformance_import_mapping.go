package dbtest

import (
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
	count, remove, err := backend.InstallImportMappingUpdateCounter(ctx, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remove()) })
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
	updates, err := count(ctx, "issue")
	require.NoError(t, err)
	require.Zero(t, updates, "reconciling related records must not update the issue mapping")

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
	for _, objectType := range []string{"issue", "label"} {
		updates, err := count(ctx, objectType)
		require.NoError(t, err)
		require.Equal(t, int64(1), updates, "changed %s mapping", objectType)
	}
	return nil
}

func checkImportMappingTargetRepair(t *testing.T, store db.Storage, backend Backend) error {
	t.Helper()
	ctx := t.Context()
	source := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	project, err := source.CreateProject(ctx, "mapping-repair")
	require.NoError(t, err)
	at := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "example", Actor: "importer", Items: []db.ImportItem{
		{ExternalID: "a", Title: "A", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at, Labels: []string{"example"}, Comments: []db.ImportComment{{ExternalID: "c", Author: "alice", Body: "comment", CreatedAt: at}}, Links: []db.ImportLink{{Type: "blocks", TargetExternalID: "b"}}},
		{ExternalID: "b", Title: "B", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at},
	}, ReconcileLabelsForUnchanged: map[string][]string{"a": {"example"}}}
	_, _, err = source.ImportBatch(ctx, batch)
	require.NoError(t, err)
	comment, err := source.ImportMappingBySource(ctx, project.ID, batch.Source, "comment", "c")
	require.NoError(t, err)
	link, err := source.ImportMappingBySource(ctx, project.ID, batch.Source, "link", db.ImportLinkExternalID("a", batch.Items[0].Links[0]))
	require.NoError(t, err)
	require.NotNil(t, comment.CommentID)
	require.NotNil(t, link.LinkID)

	for _, tc := range []struct {
		name, objectType, externalID string
		alter                        func(*db.ImportMappingExport)
	}{
		{"issue comment", "issue", "a", func(m *db.ImportMappingExport) { m.CommentID = comment.CommentID }},
		{"issue link", "issue", "a", func(m *db.ImportMappingExport) { m.LinkID = link.LinkID }},
		{"issue label", "issue", "a", func(m *db.ImportMappingExport) { m.Label = new("example") }},
		{"label comment", "label", db.ImportLabelExternalID("a", "example"), func(m *db.ImportMappingExport) { m.CommentID = comment.CommentID }},
		{"label link", "label", db.ImportLabelExternalID("a", "example"), func(m *db.ImportMappingExport) { m.LinkID = link.LinkID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, err := CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			found := false
			for _, record := range records {
				if mapping, ok := record.(*db.ImportMappingExport); ok && mapping.ObjectType == tc.objectType && mapping.ExternalID == tc.externalID {
					tc.alter(mapping)
					found = true
				}
			}
			require.True(t, found)
			require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
			restored, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, tc.objectType, tc.externalID)
			require.NoError(t, err)
			switch tc.name {
			case "issue comment", "label comment":
				require.Equal(t, comment.CommentID, restored.CommentID)
			case "issue link", "label link":
				require.Equal(t, link.LinkID, restored.LinkID)
			case "issue label":
				require.Equal(t, new("example"), restored.Label)
			}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			repaired, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, tc.objectType, tc.externalID)
			require.NoError(t, err)
			require.Nil(t, repaired.CommentID)
			require.Nil(t, repaired.LinkID)
			if tc.objectType == "issue" {
				require.Nil(t, repaired.Label)
			} else {
				require.Equal(t, new("example"), repaired.Label)
			}
		})
	}
	return nil
}

func checkRestoredImportLabelTimestamps(t *testing.T, store db.Storage, backend Backend) error {
	t.Helper()
	ctx := t.Context()
	source := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	project, err := source.CreateProject(ctx, "restored-label-versions")
	require.NoError(t, err)
	at := time.Date(2026, 5, 1, 10, 0, 0, 123000000, time.UTC)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "example", Actor: "importer", ReconcileLabelsForUnchanged: map[string][]string{}}
	for _, id := range []string{"a", "b", "c"} {
		batch.Items = append(batch.Items, db.ImportItem{ExternalID: id, Title: id, Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at, Labels: []string{"example"}})
		batch.ReconcileLabelsForUnchanged[id] = []string{"example"}
	}
	_, _, err = source.ImportBatch(ctx, batch)
	require.NoError(t, err)
	records, err := CollectImportRecords(ctx, source, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	labels := 0
	for _, record := range records {
		if mapping, ok := record.(*db.ImportMappingExport); ok && mapping.ObjectType == "label" {
			stamp := at.Format("2006-01-02T15:04:05.000Z07:00")
			if labels == 1 {
				stamp = at.Format("2006-01-02T15:04:05.000000000Z07:00")
			}
			mapping.SourceUpdatedAt = &stamp
			labels++
		}
	}
	require.Equal(t, 3, labels)
	require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{}))
	count, remove, err := backend.InstallImportMappingUpdateCounter(ctx, store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remove()) })
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	updates, err := count(ctx, "label")
	require.NoError(t, err)
	require.Zero(t, updates)
	batch.Items[0].UpdatedAt = at.Add(time.Nanosecond)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	updates, err = count(ctx, "label")
	require.NoError(t, err)
	require.Equal(t, int64(1), updates)
	return nil
}
