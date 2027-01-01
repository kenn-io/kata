package dbtest

import (
	"context"
	"database/sql"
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
	for _, metadata := range []string{
		`{"scheduled_on":20270101,"deadline_on":"2026-09-01"}`,
		`{"scheduled_on":"2026-09-01","deadline_on":{}}`,
		`{"scheduled_on":"soon","deadline_on":["2026-09-01"]}`,
	} {
		_, err := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		}).ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, metadata, unreadable.ID)
		require.NoError(t, err)
		for _, view := range []string{"all-open", "upcoming", "today", "deadlines"} {
			snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{
				View: view, ProjectUID: project.UID, SelectedIssueUID: unreadable.UID,
				TimeZone: "UTC", DefaultTimezone: "UTC", LocalDate: "2026-09-02",
			})
			require.NoError(t, err, "%s %s", view, metadata)
			require.NotNil(t, snapshot.SelectedIssue)
			if view == "all-open" {
				require.ElementsMatch(t, []string{ordinary.UID, unreadable.UID}, uiIssueUIDs(snapshot.Issues), metadata)
			}
		}
		ready, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"ready"},
			TimeZone: "UTC", DefaultTimezone: "UTC", LocalDate: "2026-09-02",
		})
		require.NoError(t, err, metadata)
		require.ElementsMatch(t, []string{ordinary.UID, unreadable.UID}, uiIssueUIDs(ready.Issues), metadata)
	}
}
