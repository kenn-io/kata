package issueapi_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/notification"
)

func TestNotifyNoReplaceRefusesHeldRequest(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, id, "notifications")
	key := "notify.cmVhZGVy"

	resp, body := daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "to": "reader", "message": "first", "replace": false})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	before, err := h.DB().MaxEventID(t.Context())
	require.NoError(t, err)
	resp, body = daemontest.PostJSON(t, ts, path, map[string]any{"actor": "other", "to": "reader", "message": "second", "replace": false})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Contains(t, string(body), "notification_held")
	require.Contains(t, string(body), `"from":"worker"`)
	require.Contains(t, string(body), `"message":"first"`)
	after, err := h.DB().MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, notification.Value{From: "worker", Message: "first"}, daemontest.ReadNotifySlot(t, h.DB(), id, key))
}

func TestNotifyNoReplaceRejectsBroadcast(t *testing.T) {
	_, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	resp, body := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, id, "notifications"), map[string]any{"actor": "worker", "broadcast": true, "message": "all", "replace": false})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
}
