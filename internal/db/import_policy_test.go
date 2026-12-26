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

func TestTickTickFirstSeparateObservation(t *testing.T) {
	for _, suffix := range []string{"", "#2026-03-20T09:00:00Z"} {
		p := db.ImportBatchParams{Source: "ticktick:project", ManageStatusSeparately: true}
		raw := "2" + suffix
		current := db.IssueStatusObservation{Raw: &raw, Version: time.Now()}
		plan, err := p.PlanImportStatusObservation(nil, &current)
		require.NoError(t, err)
		require.True(t, plan.Save)
		require.False(t, plan.Apply)
		require.Equal(t, suffix, *current.Raw)
		p.ManageStatusSeparately = false
		incoming := db.IssueStatusObservation{Raw: &raw, Version: current.Version.Add(time.Minute)}
		plan, err = p.PlanImportStatusObservation(&current, &incoming)
		require.NoError(t, err)
		require.True(t, plan.Apply)
	}
}

func TestTickTickSeparateRolloverReplay(t *testing.T) {
	p := db.ImportBatchParams{Source: "ticktick:project", ManageStatusSeparately: true}
	current := db.IssueStatusObservation{Raw: new("2#2026-03-20T09:00:00Z"), Version: time.Now()}
	next := db.IssueStatusObservation{Raw: new("0#2026-03-21T09:00:00Z"), Version: current.Version.Add(time.Minute)}
	replay := next
	plan, err := p.PlanImportStatusObservation(&current, &next)
	require.NoError(t, err)
	require.Equal(t, db.ImportStatusPlan{Save: true, Apply: true, ClearClose: true}, plan)

	// A local close must survive the next import-only poll.
	p.ManageStatusSeparately = false
	replay.Version = next.Version.Add(time.Minute)
	plan, err = p.PlanImportStatusObservation(&next, &replay)
	require.NoError(t, err)
	require.False(t, plan.Apply)
}

// A task that starts to repeat can keep an update time older than the last
// status read. Without its first date, a later move could not be recognized.
func TestFirstOccurrenceDateIsSavedWithOlderVersion(t *testing.T) {
	p := db.ImportBatchParams{Source: "todoist:project", ManageStatusSeparately: true}
	current := db.IssueStatusObservation{Raw: new("open"), Version: time.Now()}
	incoming := db.IssueStatusObservation{Raw: new("open#2026-03-20"), Version: current.Version.Add(-time.Hour)}
	plan, err := p.PlanImportStatusObservation(&current, &incoming)
	require.NoError(t, err)
	require.Equal(t, db.ImportStatusPlan{Save: true}, plan)
	require.True(t, incoming.Version.After(current.Version), "the saved version must not go back")
}
