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
	require.False(t, db.ImportOwnsSameSourceVersionStatus(params, mapping, existing, item, time.Time{}))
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
	}

	mapping := db.ImportMapping{SourceUpdatedAt: &at, SourceSnapshot: &db.SourceSnapshot{Title: new("Task")}}
	item := db.ImportItem{Title: "Task", TitlePrefix: "[GitHub #1] ", UpdatedAt: at}
	incoming := db.SnapshotImport(params, item)
	require.True(t, db.ImportPresentationTitle(mapping, db.Issue{Title: "[GitHub #1] Task"}, item, incoming))
	require.False(t, db.ImportPresentationTitle(mapping, db.Issue{Title: "Local"}, item, incoming))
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
	}
}

func TestImportSnapshotCorrectionWithoutSchedule(t *testing.T) {
	at := time.Now().UTC()
	params := db.ImportBatchParams{Source: "tracker", SourceOwnsContent: true}
	item := db.ImportItem{Title: "Task", ScheduledOn: new("2027-01-05"), UpdatedAt: at}
	mapping := db.ImportMapping{Source: params.Source, SourceUpdatedAt: &at, SourceSnapshot: db.SnapshotImport(params, item)}
	existing := db.Issue{Title: item.Title, UpdatedAt: at}
	item.Title, item.ScheduledOn = "Corrected", nil
	content, apply := db.ImportedContent(params, mapping, existing, item, db.SnapshotImport(params, item), time.Time{})
	require.True(t, apply)
	require.Equal(t, item.Title, content.Title)
}
