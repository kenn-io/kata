package daemon_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func TestNotifyNoReplaceRefusesHeldRequest(t *testing.T) {
	h, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "notifications")
	key := "notify.cmVhZGVy"

	resp, body := postJSON(t, ts, path, map[string]any{"actor": "worker", "to": "reader", "message": "first", "replace": false})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	before, err := h.DB().MaxEventID(t.Context())
	require.NoError(t, err)
	resp, body = postJSON(t, ts, path, map[string]any{"actor": "other", "to": "reader", "message": "second", "replace": false})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Contains(t, string(body), "notification_held")
	require.Contains(t, string(body), `"from":"worker"`)
	require.Contains(t, string(body), `"message":"first"`)
	after, err := h.DB().MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, notification.Value{From: "worker", Message: "first"}, readNotifySlot(t, h.DB(), id, key))
}

func TestNotifyNoReplaceRejectsBroadcast(t *testing.T) {
	_, ts, pid, id := bootstrapProjectWithIssue(t)
	resp, body := postJSON(t, ts, issueURL(pid, id, "notifications"), map[string]any{"actor": "worker", "broadcast": true, "message": "all", "replace": false})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
}

func readNotifySlot(t *testing.T, store db.Storage, issueID int64, key string) notification.Value {
	t.Helper()
	issue, err := store.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	var slots map[string]notification.Value
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &slots))
	return slots[key]
}
