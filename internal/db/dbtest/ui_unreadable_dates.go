package dbtest

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// RunUISnapshotUnreadableDatesContract stores planning dates that this version
// refuses. They must not keep the other issues, or the readable date beside
// them, from the browser.
func RunUISnapshotUnreadableDatesContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	ctx := t.Context()
	store := open(t)
	project := createCursorProject(ctx, t, store)
	ordinary := createCursorIssue(ctx, t, store, project.ID, "Ordinary issue")
	unreadable := createCursorIssue(ctx, t, store, project.ID, "Unreadable dates")
	// views lists the date views that the readable date beside a broken one
	// belongs to. Both readable dates are September 1.
	for _, tc := range []struct {
		metadata, scheduled, deadline string
		views                         []string
		readyBefore                   bool
	}{
		{`{"scheduled_on":20270101,"deadline_on":"2026-09-01"}`, "", "2026-09-01", []string{"today", "deadlines"}, true},
		{`{"scheduled_on":"2026-09-01","deadline_on":{}}`, "2026-09-01", "", []string{"today"}, false},
		{`{"scheduled_on":"soon","deadline_on":["2026-09-01"]}`, "", "", nil, true},
	} {
		_, err := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, tc.metadata, unreadable.ID)
		require.NoError(t, err)
		query := db.UISnapshotQuery{
			ProjectUID: project.UID, SelectedIssueUID: unreadable.UID,
			TimeZone: "UTC", DefaultTimezone: "UTC", LocalDate: "2026-09-02",
		}
		for _, view := range []string{"all-open", "upcoming", "today", "deadlines"} {
			query.View = view
			snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, query)
			require.NoError(t, err, "%s %s", view, tc.metadata)
			require.NotNil(t, snapshot.SelectedIssue)
			require.Equal(t, tc.scheduled, snapshot.SelectedIssue.ScheduledOnDate)
			require.Equal(t, tc.deadline, snapshot.SelectedIssue.DeadlineOnDate)
			var want []string
			if view == "all-open" {
				want = []string{ordinary.UID, unreadable.UID}
			} else if slices.Contains(tc.views, view) {
				want = []string{unreadable.UID}
			}
			require.ElementsMatch(t, want, uiIssueUIDs(snapshot.Issues), "%s %s", view, tc.metadata)
		}
		// Two weeks before the start date, only an unreadable one lets the task through.
		query.View, query.Statuses, query.ReadyAt = "all-open", []string{"ready"}, "2026-08-15T12:00:00Z"
		ready, err := store.(db.UIStore).ReadUISnapshot(ctx, query)
		require.NoError(t, err, tc.metadata)
		want := []string{ordinary.UID}
		if tc.readyBefore {
			want = append(want, unreadable.UID)
		}
		require.ElementsMatch(t, want, uiIssueUIDs(ready.Issues), tc.metadata)
	}
}
