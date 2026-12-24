package daemon_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// assertChannelClosed waits up to timeout for ch to be closed, draining any
// values delivered in the meantime. Any value received before the close is
// discarded — callers that care about delivered values should drain explicitly.
func assertChannelClosed(t *testing.T, ch <-chan httpd.StreamMsg, timeout time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-time.After(remaining):
		}
	}
	stacktest.Dump(t)
	t.Fatalf("%s: channel was not closed within %s", label, timeout)
}

// broadcastEvent constructs a synthetic issue.created event with the given
// IDs and broadcasts it through b.
func broadcastEvent(b *httpd.EventBroadcaster, projectID, eventID int64) {
	b.Broadcast(httpd.NewEventMsg(projectID, db.Event{
		ID: eventID, ProjectID: projectID, Type: "issue.created",
	}))
}

func TestBootstrapProjectUsesFastLocalBinding(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	require.NotZero(t, projectID)
	require.NoDirExists(t, filepath.Join(h.Dir, ".git"))

	aliases, err := h.DB().ProjectAliases(t.Context(), projectID)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	require.Equal(t, "local", aliases[0].AliasKind)
}
