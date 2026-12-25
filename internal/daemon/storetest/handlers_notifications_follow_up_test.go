package storetest

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// The public contract requires both fields to commit in one event on both
// stores, preserve unrelated metadata, reject invalid dates atomically, and
// treat identical repeats as no-ops.
func TestNotifyFollowUpAtomicMetadata(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Await decision", Author: "coordinator"})
		require.NoError(t, err)
		other, err := json.Marshal(notification.Value{From: "other-sender", Message: "Keep this ask"})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
			IssueID: issue.ID,
			Actor:   "coordinator",
			Patch:   map[string]jsontext.Value{"context": jsontext.Value(`{"keep":true}`), notification.MetadataKey("other-person"): other},
		})
		require.NoError(t, err)
		seeded, err := store.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)

		server := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now()})
		t.Cleanup(func() { _ = server.Close() })
		ts := httptest.NewServer(server.Handler())
		t.Cleanup(ts.Close)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
		body := map[string]any{"actor": "coordinator", "to": "alex-outside", "message": "Please decide", "scheduled_on": "2099-11-10"}

		before, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		resp, raw := daemontest.PostJSON(t, ts, path, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var out struct {
			Issue   db.Issue `json:"issue"`
			Changed bool     `json:"changed"`
			Event   db.Event `json:"event"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.JSONEq(t, `"2099-11-10"`, string(daemontest.NotificationMetadataValue(t, out.Issue.Metadata, "scheduled_on")))
		require.JSONEq(t, `{"keep":true}`, string(daemontest.NotificationMetadataValue(t, out.Issue.Metadata, "context")))
		require.JSONEq(t, string(other), string(daemontest.NotificationMetadataValue(t, out.Issue.Metadata, notification.MetadataKey("other-person"))))
		require.True(t, out.Changed)

		events, err := store.EventsAfter(t.Context(), db.EventsAfterParams{AfterID: before, ProjectID: project.ID, IssueUID: issue.UID, Limit: 10})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, events[0].UID, out.Event.UID)
		var payload struct {
			Diff map[string]struct {
				To jsontext.Value `json:"to"`
			} `json:"diff"`
		}
		require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
		require.Len(t, payload.Diff, 2)
		require.JSONEq(t, `"2099-11-10"`, string(payload.Diff["scheduled_on"].To))
		require.JSONEq(t, `{"from":"coordinator","message":"Please decide"}`, string(payload.Diff[notification.MetadataKey("alex-outside")].To))

		saved, err := store.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		require.Equal(t, seeded.Revision+1, saved.Revision)

		// Invalid dates reject both fields without touching metadata or events.
		for _, value := range []any{"bad-date", "", "-", "2099-02-30", 123, false} {
			body["scheduled_on"] = value
			body["message"] = "Must not replace the ask"
			resp, raw = daemontest.PostJSON(t, ts, path, body)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
			if _, ok := value.(string); ok {
				require.Contains(t, string(raw), `"code":"invalid_metadata_value"`)
			}
			current, err := store.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Equal(t, saved, current)
			after, err := store.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, events[0].ID, after)
		}

		// Identical repeat returns changed=false and emits no event.
		body["scheduled_on"] = "2099-11-10"
		body["message"] = "Please decide"
		resp, raw = daemontest.PostJSON(t, ts, path, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		require.NoError(t, json.Unmarshal(raw, &out))
		require.False(t, out.Changed)
		var repeat map[string]any
		require.NoError(t, json.Unmarshal(raw, &repeat))
		require.NotContains(t, repeat, "event")
		require.NotContains(t, repeat, "scheduled_on")
		cursor, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, events[0].ID, cursor)

		// Valid schedule formats are retained verbatim.
		for _, value := range []string{"2099-11-10", "2099-11-10T09:30", "2099-11-10T09:30:00Z", "2099-11-10T09:30[America/New_York]"} {
			body["scheduled_on"] = value
			resp, raw = daemontest.PostJSON(t, ts, path, body)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
			require.NoError(t, json.Unmarshal(raw, &out))
			require.JSONEq(t, fmt.Sprintf("%q", value), string(daemontest.NotificationMetadataValue(t, out.Issue.Metadata, "scheduled_on")))
		}
	})
}
