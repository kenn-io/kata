package tuiclient

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMoveIssueNeedsDaemonWithSubtreeMoves(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":true,"api_schema_version":"0.34.0"}`)
			return
		}
		posts.Add(1)
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, srv.Client()).MoveIssue(t.Context(), 7, "bbbb",
		MoveInput{Actor: "alice", ToProjectUID: "uid-2", DryRun: true})
	require.ErrorContains(t, err, "0.35.0")
	require.ErrorContains(t, err, "upgrade the daemon")
	require.Zero(t, posts.Load(), "an old daemon is never sent a move it would run as a single-issue move")
}
