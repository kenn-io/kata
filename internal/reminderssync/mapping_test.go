package reminderssync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuildImportBatchMapsContentAndStatus(t *testing.T) {
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	due := at.Add(2 * time.Hour)
	start := at.Add(time.Hour)
	created := at.Add(-time.Hour)
	reminder := Reminder{ID: "reminder/1", ListID: "list-1", Title: "Buy milk", Notes: "From the market", Completed: true, Priority: 7, DueAt: &due, StartAt: &start, CreatedAt: &created, UpdatedAt: &at}
	batch, next, err := BuildImportBatch(Config{ListID: "list-1", StatusSync: "one-way"}, Snapshot{List: List{ID: "list-1", Name: "Work"}, Reminders: []Reminder{reminder}, Complete: true}, Checkpoint{Versions: map[string]ReminderVersion{}}, at)
	require.NoError(t, err)
	require.Len(t, batch.Items, 1)
	item := batch.Items[0]
	require.Equal(t, "reminder:reminder/1", item.ExternalID)
	require.Equal(t, "[Apple Reminders] Buy milk", item.Title)
	require.Equal(t, "closed", item.Status)
	require.Equal(t, int64(3), *item.Priority)
	require.Contains(t, item.Body, "From the market")
	require.Contains(t, item.Body, "Start: 2026-12-19T11:00:00Z")
	require.Contains(t, item.Body, "Due: 2026-12-19T12:00:00Z")
	require.Contains(t, item.Body, "Priority: 7")
	require.Contains(t, item.Body, "Imported from Apple Reminders")
	require.Equal(t, "true", *batch.ImportStatusObservations[item.ExternalID].Raw)
	require.Equal(t, 1, len(next.Versions))
}

func TestBuildImportBatchRejectsIncompleteAndCrossListData(t *testing.T) {
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	base := Snapshot{List: List{ID: "list-1"}, Reminders: []Reminder{{ID: "r1", ListID: "list-1"}}, Complete: false}
	_, _, err := BuildImportBatch(Config{ListID: "list-1"}, base, Checkpoint{Versions: map[string]ReminderVersion{}}, at)
	require.Error(t, err)
	base.Complete = true
	base.Reminders[0].ListID = "other"
	_, _, err = BuildImportBatch(Config{ListID: "list-1"}, base, Checkpoint{Versions: map[string]ReminderVersion{}}, at)
	require.Error(t, err)
}

func TestBuildImportBatchDoesNotDeleteMissingReminders(t *testing.T) {
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	old := Checkpoint{Versions: map[string]ReminderVersion{"r1": {Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", FirstSeen: at, Version: at}}}
	_, next, err := BuildImportBatch(Config{ListID: "list-1"}, Snapshot{List: List{ID: "list-1"}, Complete: true}, old, at)
	require.NoError(t, err)
	require.Contains(t, next.Versions, "r1")
}

func TestMapPriorityMatchesKataOrdering(t *testing.T) {
	for _, test := range []struct {
		name  string
		input int
		want  int64
	}{
		{name: "highest", input: 1, want: 1},
		{name: "highest boundary", input: 3, want: 1},
		{name: "medium boundary", input: 4, want: 2},
		{name: "medium", input: 5, want: 2},
		{name: "medium upper boundary", input: 6, want: 2},
		{name: "lowest boundary", input: 7, want: 3},
		{name: "lowest", input: 9, want: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := mapPriority(test.input)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, test.want, *got)
		})
	}
}
