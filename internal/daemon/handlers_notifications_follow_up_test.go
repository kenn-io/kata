package daemon_test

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
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func notificationMetadataValue(t require.TestingT, raw db.JSONBlob, key string) jsontext.Value {
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(raw), &values))
	return values[key]
}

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

		server := daemon.NewServer(daemon.ServerConfig{DB: store, StartedAt: time.Now()})
		t.Cleanup(func() { _ = server.Close() })
		ts := httptest.NewServer(server.Handler())
		t.Cleanup(ts.Close)
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
		body := map[string]any{"actor": "coordinator", "to": "alex-outside", "message": "Please decide", "scheduled_on": "2099-11-10"}

		before, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		resp, raw := postJSON(t, ts, path, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var out struct {
			Issue   db.Issue `json:"issue"`
			Changed bool     `json:"changed"`
			Event   db.Event `json:"event"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.JSONEq(t, `"2099-11-10"`, string(notificationMetadataValue(t, out.Issue.Metadata, "scheduled_on")))
		require.JSONEq(t, `{"keep":true}`, string(notificationMetadataValue(t, out.Issue.Metadata, "context")))
		require.JSONEq(t, string(other), string(notificationMetadataValue(t, out.Issue.Metadata, notification.MetadataKey("other-person"))))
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
			resp, raw = postJSON(t, ts, path, body)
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
		resp, raw = postJSON(t, ts, path, body)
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
			resp, raw = postJSON(t, ts, path, body)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
			require.NoError(t, json.Unmarshal(raw, &out))
			require.JSONEq(t, fmt.Sprintf("%q", value), string(notificationMetadataValue(t, out.Issue.Metadata, "scheduled_on")))
		}
	})
}

// Rejections commit neither the notification nor scheduled_on.
func TestNotifyFollowUpRejectionsPreserveBothFields(t *testing.T) {
	h, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "notifications")
	saved, err := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, err)
	for _, tc := range []struct {
		body   map[string]any
		status int
	}{
		{map[string]any{"actor": "sender", "broadcast": true, "message": "Ask", "scheduled_on": "2099-11-11"}, http.StatusBadRequest},
		{map[string]any{"actor": "sender", "to": "alex", "re": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "message": "Ask", "scheduled_on": "2099-11-11"}, http.StatusNotFound},
		{map[string]any{"actor": "sender", "to": "alex", "message": "", "scheduled_on": "2099-11-11"}, http.StatusBadRequest},
	} {
		before, err := h.DB().MaxEventID(t.Context())
		require.NoError(t, err)
		resp, raw := postJSON(t, ts, path, tc.body)
		require.Equal(t, tc.status, resp.StatusCode, string(raw))
		after, err := h.DB().IssueByID(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, saved, after)
		cursor, err := h.DB().MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, before, cursor)
	}
}

func TestNotifyFollowUpPushSpokeActorAndClaim(t *testing.T) {
	env, project, issue := pushSpokeNotificationFixture(t)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
	resp, raw := envDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "request-agent", "to": "alex", "message": "Ask", "scheduled_on": "2099-11-10"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	saved, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.JSONEq(t, `"2099-11-10"`, string(notificationMetadataValue(t, saved.Metadata, "scheduled_on")))
	var request notification.Value
	require.NoError(t, json.Unmarshal(notificationMetadataValue(t, saved.Metadata, notification.MetadataKey("alex")), &request))
	require.Equal(t, "request-agent", request.From)

	// Another holder's hard claim rejects the combined request, including its date.
	require.NoError(t, env.DB.ApplyClaimStatus(t.Context(), project.ID, issue.UID, db.ClaimStatus{
		Held:   true,
		Holder: db.ClaimPrincipal{HolderInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Holder: "other-agent"},
		Claim: &db.IssueClaim{
			ClaimUID:          "01HZNQ7VFPK1XGD8R5MABCD4CB",
			IssueUID:          issue.UID,
			HolderInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			Holder:            "other-agent",
			ClaimKind:         "hard",
			AcquiredAt:        time.Now().UTC(),
			UpdatedAt:         time.Now().UTC(),
			Revision:          2,
		},
		HubNow: time.Now().UTC(),
	}))
	resp, raw = envDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "request-agent", "to": "alex", "message": "Replace", "scheduled_on": "2099-11-11"}, nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	after, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, saved.Metadata, after.Metadata)
}
