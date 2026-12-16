package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
)

func TestChecklistActionsAndShow(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Prepare export")
	runCLI(t, env, dir, "meta", "set", ref, "context", "keep")
	out := runCLI(t, env, dir, "--json", "checklist", "add", ref, "Review output", "--if-match", "rev-2")
	var patch metaPatchResponse
	require.NoError(t, json.Unmarshal([]byte(out), &patch))
	var items []struct{ ID, Text string }
	require.NoError(t, json.Unmarshal(patch.Issue.Metadata["checklist"], &items))
	require.Len(t, items, 1)
	id := items[0].ID
	require.True(t, uid.Valid(id))
	assert.Equal(t, "Review output", items[0].Text)
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "[ ] "+id+" Review output")

	agentEdit := runCLI(t, env, dir, "--agent", "checklist", "done", ref, id)
	assert.Contains(t, agentEdit, "item_id="+id)
	runCLI(t, env, dir, "checklist", "rename", ref, id, "Review logs")
	shown := runCLI(t, env, dir, "show", ref)
	assert.Contains(t, shown, "[x] "+id+" Review logs")
	assert.Contains(t, shown, "context = \"keep\"")
	assert.NotContains(t, shown, "checklist =")
	agent := runCLI(t, env, dir, "--agent", "show", ref)
	assert.Contains(t, agent, "id="+id)
	assert.Contains(t, agent, "done=true")
	assert.NotContains(t, agent, "key=checklist")
	_, stderr, err := runCLIWithErr(t, env, dir, "checklist", "remove", ref, id, "--if-match", "2")
	requireCLIError(t, err, ExitConfirm)
	assert.Contains(t, stderr, "revision conflict")

	runCLI(t, env, dir, "checklist", "undone", ref, id)
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "[ ] "+id+" Review logs")
	runCLI(t, env, dir, "checklist", "remove", ref, id)
	assert.JSONEq(t, "[]", runCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistRejectsAmbiguousItemAndBlankText(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Check inputs")
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	raw := fmt.Sprintf(`[{"id":%q,"text":"One","done":true},{"id":%q,"text":"Two","done":false}]`, id, id)
	runCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	_, stderr, err := runCLIWithErr(t, env, dir, "checklist", "remove", ref, id)
	requireCLIError(t, err, ExitValidation)
	assert.Contains(t, stderr, "duplicate")
	_, _, err = runCLIWithErr(t, env, dir, "checklist", "add", ref, "  ")
	requireCLIError(t, err, ExitValidation)
	assert.JSONEq(t, raw, runCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistGuardsSnapshotWithoutExplicitRevision(t *testing.T) {
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = fmt.Fprint(w, `{"project":{"id":7,"name":"example-project"}}`)
		case "/api/v1/projects/7/issues/abc4/metadata":
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `{"issue":{"short_id":"abc4","revision":6,"metadata":{}}}`)
				return
			}
			writes.Add(1)
			assert.Equal(t, `"rev-6"`, r.Header.Get("If-Match"))
			http.Error(w, `{"error":"stale revision"}`, http.StatusPreconditionFailed)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"--project", "example-project", "checklist", "add", "abc4", "Read report")
	requireCLIError(t, err, ExitConfirm)
	assert.Equal(t, int32(1), writes.Load())
}
