package tui

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

func TestUndoCloseSuppressesSurface(t *testing.T) {
	var surfaces []string
	hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/instance":
			return jsonResponse(t, map[string]any{"instance_uid": "instance-1"}), nil
		case "/api/v1/projects/7/issues/issue-1":
			return jsonResponse(t, map[string]any{"issue": map[string]any{
				"uid": "issue-1", "project_id": 7, "status": "open", "revision": 5,
			}}), nil
		case "/api/v1/projects/7/issues/issue-1/actions/close":
			surfaces = append(surfaces, req.Header.Get("X-Kata-Surface"))
			return jsonResponse(t, map[string]any{
				"issue":   map[string]any{"uid": "issue-1", "project_id": 7, "status": "closed", "revision": 6},
				"changed": true,
			}), nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})}
	client := tuiclient.NewClient("http://127.0.0.1:7777", hc)
	undo := newUndoClient(client)
	done := "done"
	entry := undoEntry{
		kind: "reopen", uid: "issue-1", projectID: 7, instanceUID: "instance-1", revision: 5,
		actor: "user-a", before: tuiclient.Issue{Status: "closed", ClosedReason: &done, Revision: 4},
		after: tuiclient.Issue{Status: "open", Revision: 5},
	}
	outcome := undo.undo(t.Context(), entry, undoOptions{})
	require.NoError(t, outcome.err)
	require.True(t, outcome.changed)
	outcome.attempt.complete()

	assert.Equal(t, []string{""}, surfaces)

	outcome = undo.undo(t.Context(), entry, undoOptions{evidenceRequired: true, evidence: &tuiclient.CloseInput{
		Actor: "user-a", Reason: "done", Message: "Completed the requested work and checked the result.",
	}})
	require.NoError(t, outcome.err)
	require.True(t, outcome.changed)
	outcome.attempt.complete()

	assert.Equal(t, []string{"", ""}, surfaces)
}
