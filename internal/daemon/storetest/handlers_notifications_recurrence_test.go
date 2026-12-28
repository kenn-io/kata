package storetest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// A follow-up date parks this occurrence only. The series keeps its rule, and
// the next occurrence keeps the date that the rule gives.
func TestNotifyFollowUpKeepsRecurrence(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Weekly review", Author: "coordinator"})
		require.NoError(t, err)
		server := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now()})
		t.Cleanup(func() { _ = server.Close() })
		ts := httptest.NewServer(server.Handler())
		t.Cleanup(ts.Close)
		base := fmt.Sprintf("/api/v1/projects/%d", project.ID)
		resp, raw := daemontest.PostJSON(t, ts, base+"/recurrences", map[string]any{
			"actor": "coordinator", "initial_issue_ref": issue.ShortID, "rrule": "FREQ=WEEKLY", "dtstart": "2099-11-02", "timezone": "UTC",
			"template": map[string]any{"title": "Weekly review"},
		})
		require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
		seriesBefore, err := store.ListRecurrencesByProject(t.Context(), project.ID)
		require.NoError(t, err)
		require.Len(t, seriesBefore, 1)
		before, err := store.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		require.NotNil(t, before.RecurrenceID)

		resp, raw = daemontest.PostJSON(t, ts, base+"/issues/"+issue.ShortID+"/notifications", map[string]any{
			"actor": "coordinator", "to": "alex", "message": "Please decide", "scheduled_on": "2099-11-04",
		})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		after, err := store.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		require.JSONEq(t, `"2099-11-04"`, string(daemontest.NotificationMetadataValue(t, after.Metadata, "scheduled_on")))
		assert.Equal(t, before.RecurrenceID, after.RecurrenceID)
		assert.Equal(t, before.OccurrenceKey, after.OccurrenceKey)
		seriesAfter, err := store.ListRecurrencesByProject(t.Context(), project.ID)
		require.NoError(t, err)
		assert.Equal(t, seriesBefore, seriesAfter)

		_, _, _, err = store.CloseIssue(t.Context(), issue.ID, "done", "coordinator", "Completed the weekly review and recorded the decision.", nil)
		require.NoError(t, err)
		issues, err := store.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID, Status: "open"})
		require.NoError(t, err)
		require.Len(t, issues, 1)
		assert.JSONEq(t, `"2099-11-09"`, string(daemontest.NotificationMetadataValue(t, issues[0].Metadata, "scheduled_on")))
	})
}
