package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// Rejections commit neither the notification nor scheduled_on.
func TestNotifyFollowUpRejectionsPreserveBothFields(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, id, "notifications")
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
		resp, raw := daemontest.PostJSON(t, ts, path, tc.body)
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
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "request-agent", "to": "alex", "message": "Ask", "scheduled_on": "2099-11-10"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	saved, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.JSONEq(t, `"2099-11-10"`, string(daemontest.NotificationMetadataValue(t, saved.Metadata, "scheduled_on")))
	var request notification.Value
	require.NoError(t, json.Unmarshal(daemontest.NotificationMetadataValue(t, saved.Metadata, notification.MetadataKey("alex")), &request))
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
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "request-agent", "to": "alex", "message": "Replace", "scheduled_on": "2099-11-11"}, nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	after, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, saved.Metadata, after.Metadata)
}
