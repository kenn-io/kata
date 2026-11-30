package daemon_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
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

func TestNotifyClearIfFromClearsOnlyMatchingSender(t *testing.T) {
	h, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "notifications/clear")
	key := "notify.cmVhZGVy"
	seed := func(from string) {
		_, err := h.DB().PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: id, Actor: from, Patch: map[string]jsontext.Value{
			key: jsontext.Value(`{"from":"` + from + `","message":"please look"}`),
		}})
		require.NoError(t, err)
	}

	seed("alice")
	resp, body := postJSON(t, ts, path, map[string]any{"actor": "bob", "to": "reader", "if_from": "bob"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	require.False(t, out.Changed)
	require.Equal(t, notification.Value{From: "alice", Message: "please look"}, readNotifySlot(t, h.DB(), id, key))

	resp, body = postJSON(t, ts, path, map[string]any{"actor": "bob", "to": "reader", "if_from": "alice"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &out))
	require.True(t, out.Changed)
	issue, err := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, err)
	require.NotContains(t, string(issue.Metadata), key)

	const federatedSender = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	seed(federatedSender)
	resp, body = postJSON(t, ts, path, map[string]any{"actor": "bob", "to": "reader", "if_from": "Ana"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &out))
	require.False(t, out.Changed)
	resp, body = postJSON(t, ts, path, map[string]any{"actor": "bob", "to": "reader", "if_from": federatedSender})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &out))
	require.True(t, out.Changed)
}

func TestNotifyClearIfFromValidation(t *testing.T) {
	_, ts, pid, id := bootstrapProjectWithIssue(t)
	path := issueURL(pid, id, "notifications/clear")
	for name, tc := range map[string]struct {
		body map[string]any
		code string
	}{
		"missing if_from":   {map[string]any{"actor": "a", "to": "reader"}, "validation"},
		"blank if_from":     {map[string]any{"actor": "a", "to": "reader", "if_from": "  "}, "validation"},
		"missing recipient": {map[string]any{"actor": "a", "if_from": "a"}, "validation"},
	} {
		resp, raw := postJSON(t, ts, path, tc.body)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, name+": "+string(raw))
		require.Contains(t, string(raw), `"`+tc.code+`"`, name+": "+string(raw))
	}
}

func readNotifySlot(t *testing.T, store db.Storage, issueID int64, key string) notification.Value {
	t.Helper()
	issue, err := store.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	var slots map[string]notification.Value
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &slots))
	return slots[key]
}

func TestScopedClearIfFromRequiresVisibleRequest(t *testing.T) {
	for _, outside := range []bool{true, false} {
		t.Run(fmt.Sprintf("outside=%t", outside), func(t *testing.T) {
			env, p, source, target, _ := scopedReplyFixture(t, outside)
			key := "notify.cmVhZGVy"
			_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: source.ID, Actor: "coordinator", Patch: map[string]jsontext.Value{
				key: jsontext.Value(fmt.Sprintf(`{"from":"lead","message":"private","re":%q}`, target.UID)),
			}})
			require.NoError(t, err)
			before, err := env.DB.IssueByID(t.Context(), source.ID)
			require.NoError(t, err)
			path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications/clear", p.ID, source.ShortID)
			resp, body := envDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "if_from": "lead"}, map[string]string{"Authorization": "Bearer worker-token"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var result struct {
				Changed bool `json:"changed"`
			}
			require.NoError(t, json.Unmarshal(body, &result))
			require.Equal(t, !outside, result.Changed)
			after, err := env.DB.IssueByID(t.Context(), source.ID)
			require.NoError(t, err)
			if outside {
				require.Equal(t, before.Metadata, after.Metadata)
			} else {
				require.NotContains(t, string(after.Metadata), key)
			}
		})
	}
}
