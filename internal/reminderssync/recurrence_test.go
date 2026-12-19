package reminderssync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRecurringReminderFollowsApple(t *testing.T) {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store, binding := remindersRecoveryDB(t)
			raw, err := EncodeConfig(Config{ListID: "list-1", StatusSync: mode})
			require.NoError(t, err)
			binding, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
				ProjectID: binding.ProjectID, Provider: binding.Provider, SourceKey: binding.SourceKey,
				RemoteID: binding.RemoteID, Config: raw, DisplayName: "Work", IntervalSeconds: 300,
			})
			require.NoError(t, err)
			first := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			due := first.Add(time.Hour)
			item := Reminder{ID: "daily", ListID: "list-1", Title: "Water plants", IsRecurring: true, UpdatedAt: &first, DueAt: &due}
			items := []Reminder{item}
			writes := 0
			list := List{ID: "list-1", Name: "Work", CanWrite: true}
			client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
				switch action {
				case "lists":
					return encodedNative(t, []List{list}), nil
				case "snapshot":
					return encodedNative(t, Snapshot{List: list, Complete: true, Reminders: items}), nil
				case "get":
					return encodedNative(t, item), nil
				default:
					writes++
					return nil, blocked("unexpected write")
				}
			})
			runner := NewRunner(RunnerConfig{Store: store, Fetcher: client})
			syncOnce := func() {
				t.Helper()
				_, runErr := runner.RunOnce(ctx, binding.ID)
				require.NoError(t, runErr)
			}
			syncOnce()
			issue := remindersRecoveryIssue(t, store, binding, item.ID)
			_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "Local close", nil)
			require.NoError(t, err)
			// Apple can advance to another open occurrence between two polls.
			next := due.AddDate(0, 0, 1)
			updated := time.Now().UTC().Add(time.Minute)
			item.DueAt = &next
			item.UpdatedAt = &updated
			// Some stores retain the completed occurrence under a new ID
			// with no rule. Keep that history separate from the open series.
			history := items[0]
			history.ID = "completed-copy"
			history.IsRecurring = false
			history.Completed = true
			items = []Reminder{item, history}
			syncOnce()
			current := remindersRecoveryIssue(t, store, binding, item.ID)
			require.Equal(t, issue.ID, current.ID)
			past := remindersRecoveryIssue(t, store, binding, history.ID)
			require.NotEqual(t, current.ID, past.ID)
			require.Equal(t, "closed", past.Status)
			require.Equal(t, "open", current.Status)
			require.Contains(t, current.Body, next.Format(time.RFC3339))
			pending, err := store.CountPendingIssueStatuses(ctx, binding.ID)
			require.NoError(t, err)
			require.Zero(t, pending)
			syncOnce()
			require.Equal(t, current.Revision, remindersRecoveryIssue(t, store, binding, item.ID).Revision)
			// A distinct EventKit ID must never be merged by title or schedule.
			later := updated.Add(time.Hour)
			items[0].Completed = true
			items[0].UpdatedAt = &later
			other := item
			other.ID = "next"
			items = append(items, other)
			syncOnce()
			require.Equal(t, "closed", remindersRecoveryIssue(t, store, binding, item.ID).Status)
			newIssue := remindersRecoveryIssue(t, store, binding, other.ID)
			require.NotEqual(t, current.ID, newIssue.ID)
			require.Equal(t, "open", newIssue.Status)
			require.Zero(t, writes)
		})
	}
}

func TestRecurringReminderObservationUsesStartOnlyWithoutDue(t *testing.T) {
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	next := at.AddDate(0, 0, 1)
	item := Reminder{IsRecurring: true, StartAt: &at}
	first := reminderStatusRaw(item)
	item.StartAt = &next
	require.NotEqual(t, first, reminderStatusRaw(item))
	item.DueAt = &at
	require.Equal(t, first, reminderStatusRaw(item))
	item.IsRecurring = false
	require.Equal(t, "false", reminderStatusRaw(item))
}
