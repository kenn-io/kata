package db_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestImportSnapshotReplay(t *testing.T) {
	at := time.Now().UTC()
	params := db.ImportBatchParams{SourceOwnsContent: true, ReconcileStatusForUnchanged: true}
	item := db.ImportItem{Title: "Task", Status: "open", UpdatedAt: at}
	mapping := db.ImportMapping{SourceUpdatedAt: &at, SourceSnapshot: db.SnapshotImport(params, item)}
	existing := db.Issue{Title: "Task", Status: "closed", UpdatedAt: at}
	require.False(t, db.ImportOwnsSameSourceVersionStatus(params, mapping, existing, item))
	item.Labels = []string{"bug"}
	require.False(t, db.ImportSourceNewer(mapping, existing, item, db.SnapshotImport(params, item)))
}

func TestImportSnapshotPrefix(t *testing.T) {
	at := time.Now().UTC()
	params := db.ImportBatchParams{SourceOwnsContent: true}
	for _, tc := range []struct{ old, local, want string }{
		{"[EX-1] Task", "[EX-1] Task", "[NEW-1] Task"},
		{"Task", "[NEW-1] Task", "[NEW-1] Task"},
	} {
		item := db.ImportItem{Title: tc.old, SourceTitle: new("Task"), TitlePrefix: "[EX-1] ", UpdatedAt: at}
		mapping := db.ImportMapping{SourceUpdatedAt: &at, SourceSnapshot: db.SnapshotImport(params, item)}
		existing := db.Issue{Title: tc.local}
		item.TitlePrefix = "[NEW-1] "
		item.Title = "[NEW-1] Task"
		if tc.old == "Task" {
			item.Title = "Task"
		}
		incoming := db.SnapshotImport(params, item)
		require.Equal(t, tc.want != tc.local, db.ImportPresentationTitle(mapping, existing, item, incoming))
		item.UpdatedAt = at.Add(time.Minute)
		got, _ := db.ImportedContent(params, mapping, existing, item, incoming, time.Time{})
		require.Equal(t, tc.want, got.Title)
	}
}

func TestImportSnapshotCloseTime(t *testing.T) {
	at := time.Now().UTC()
	later := at.Add(time.Hour)
	params := db.ImportBatchParams{SourceOwnsContent: true}
	for _, synthetic := range []bool{true, false} {
		item := db.ImportItem{Title: "Task", Status: "closed", ClosedAt: &at, UpdatedAt: at, ClosedAtFromEdit: synthetic}
		mapping := db.ImportMapping{SourceUpdatedAt: &at, SourceSnapshot: db.SnapshotImport(params, item)}
		require.False(t, db.ImportNeedsReopenTime(mapping, item, mapping.SourceSnapshot))
		item.Title, item.UpdatedAt, item.ClosedAt = "Corrected", later, &later
		incoming := db.SnapshotImport(params, item)
		require.Equal(t, !synthetic, db.ImportNeedsReopenTime(mapping, item, incoming))
		got, _ := db.ImportedContent(params, mapping, db.Issue{Status: "open"}, item, incoming, at.Add(time.Minute))
		require.Equal(t, synthetic, got.Status == "open")
	}
}

func TestImportLegacyGitHubPrefix(t *testing.T) {
	at := time.Now().UTC()
	mapping := db.ImportMapping{SourceUpdatedAt: &at, SourceSnapshot: &db.SourceSnapshot{Title: new("Task")}}
	item := db.ImportItem{Title: "Task", TitlePrefix: "[GitHub #1] ", UpdatedAt: at}
	incoming := db.SnapshotImport(db.ImportBatchParams{SourceOwnsContent: true}, item)
	require.True(t, db.ImportPresentationTitle(mapping, db.Issue{Title: "[GitHub #1] Task"}, item, incoming))
	require.False(t, db.ImportPresentationTitle(mapping, db.Issue{Title: "Local"}, item, incoming))
}
