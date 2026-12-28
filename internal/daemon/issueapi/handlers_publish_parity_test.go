package issueapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
)

// TestMutationRoutesPublishToBothSinks drives representative mutation routes
// against a live broadcaster subscription and a recording hook sink, and
// asserts the same event ids arrive on both, in the same order. That pairing
// is the invariant EventPublisher owns; before it existed, dropping the hook
// enqueue at a single call site was invisible to every other test.
func TestMutationRoutesPublishToBothSinks(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	h, pid := daemontest.BootstrapProject(t, daemontest.WithHooksSink(sink), daemontest.WithBroadcaster(broadcaster))
	ts := h.Ts.(*httptest.Server)
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: pid})
	defer sub.Unsub()

	resp, body := daemontest.PostJSON(t, ts, daemontest.IssuesURL(pid),
		map[string]any{"actor": "agent-1", "title": "parity", "body": "details"})
	require.Equalf(t, 200, resp.StatusCode, "create issue: %s", string(body))

	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	ref := created.Issue.ShortID
	require.NotEmpty(t, ref)

	resp, body = daemontest.PostJSON(t, ts, daemontest.IssueURLRef(pid, ref, "comments"),
		map[string]any{"actor": "agent-1", "body": "a comment"})
	require.Equalf(t, 200, resp.StatusCode, "add comment: %s", string(body))

	resp, body = daemontest.PostJSON(t, ts, daemontest.IssueURLRef(pid, ref, "labels"),
		map[string]any{"actor": "agent-1", "label": "parity-label"})
	require.Equalf(t, 200, resp.StatusCode, "add label: %s", string(body))

	// The edit route emits several events in one call; their order is the
	// DB.EditIssueAtomic emission-order contract documented by editIssueHandler.
	resp, body = daemontest.PatchJSON(t, ts, daemontest.IssueURLRef(pid, ref, ""),
		map[string]any{"actor": "agent-1", "title": "parity edited", "set_priority": 1})
	require.Equalf(t, 200, resp.StatusCode, "edit issue: %s", string(body))

	resp, body = daemontest.PostJSON(t, ts, daemontest.ProjectPath(pid)+"/ready/actions/claim",
		map[string]any{"actor": "agent-1", "ttl_seconds": 300})
	require.Equalf(t, 200, resp.StatusCode, "claim next: %s", body)

	broadcastIDs := daemontest.DrainBroadcastIDs(t, sub.Ch, 250*time.Millisecond)

	var assignedID int64
	var hookIDs []int64
	for _, evt := range sink.Snapshot() {
		if evt.Type == "issue.assigned" {
			assignedID = evt.ID
		}
		hookIDs = append(hookIDs, evt.ID)
	}

	require.NotZero(t, assignedID)
	require.Contains(t, broadcastIDs, assignedID)
	assert.Equal(t, broadcastIDs, hookIDs,
		"every broadcast event must also reach the hook sink, in the same order")
}
