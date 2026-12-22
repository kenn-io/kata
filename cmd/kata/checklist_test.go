package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/uid"
)

func TestChecklistActionsAndShow(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Prepare export")
	runCLI(t, env, dir, "meta", "set", ref, "context", "keep")
	out := runCLI(t, env, dir, "--json", "checklist", "add", ref, "Review output", "--if-match", "rev-2")
	var patch struct {
		metaPatchResponse
		ItemID string `json:"item_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &patch))
	var items []struct{ ID, Text string }
	require.NoError(t, json.Unmarshal(patch.Issue.Metadata["checklist"], &items))
	require.Len(t, items, 1)
	id := items[0].ID
	require.True(t, uid.Valid(id))
	assert.Equal(t, id, patch.ItemID)
	assert.Equal(t, "Review output", items[0].Text)
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "[ ] "+id+" Review output")

	agentEdit := runCLI(t, env, dir, "--agent", "checklist", "done", ref, id)
	assert.Contains(t, agentEdit, "item_id="+id)
	runCLI(t, env, dir, "checklist", "rename", ref, id, "Review logs")
	shown := runCLI(t, env, dir, "show", ref)
	assert.Contains(t, shown, "[x] "+id+" Review logs")
	assert.Contains(t, shown, "context = \"keep\"")
	assert.NotContains(t, shown, "checklist =")
	raw := runCLI(t, env, dir, "meta", "get", ref, "checklist")
	for _, agent := range []string{
		runCLI(t, env, dir, "--agent", "show", ref),
		runCLI(t, env, dir, "--agent", "next", "--full"),
	} {
		assert.Contains(t, agent, "Checklist:\n- id="+id+` done=true text="Review logs"`)
		assert.Contains(t, agent, "- key=checklist value="+agentValue(raw))
	}
	_, stderr, err := runCLIWithErr(t, env, dir, "checklist", "remove", ref, id, "--if-match", "2")
	assert.Equal(t, "revision_conflict", requireCLIError(t, err, ExitConfirm).Code)
	assert.Contains(t, stderr, "revision conflict")

	runCLI(t, env, dir, "checklist", "undone", ref, id)
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "[ ] "+id+" Review logs")
	runCLI(t, env, dir, "checklist", "remove", ref, id)
	assert.JSONEq(t, "[]", runCLI(t, env, dir, "meta", "get", ref, "checklist"))
	empty := runCLI(t, env, dir, "--agent", "show", ref)
	assert.Contains(t, empty, "- key=checklist value=[]")
	assert.NotContains(t, empty, "Checklist:")
}

func TestChecklistRejectsAmbiguousItemAndBlankText(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Check inputs")
	const id = testfix.ChecklistID
	raw := fmt.Sprintf(`[{"id":%q,"text":"One","done":true},{"id":%q,"text":"Two","done":false}]`, id, id)
	runCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	_, stderr, err := runCLIWithErr(t, env, dir, "checklist", "remove", ref, id)
	assert.Contains(t, requireCLIError(t, err, ExitValidation).Message, id)
	assert.Contains(t, stderr, "duplicate")
	_, _, err = runCLIWithErr(t, env, dir, "checklist", "add", ref, "  ")
	assert.Contains(t, requireCLIError(t, err, ExitValidation).Message, "text must not be blank")
	_, _, err = runCLIWithErr(t, env, dir, "checklist", "add", ref, "New", "--if-match", " ")
	assert.Contains(t, requireCLIError(t, err, ExitValidation).Message, "--if-match must be a revision")
	assert.JSONEq(t, raw, runCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistGuardsSnapshotWithoutExplicitRevision(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Review export")
	const competing = `[{"id":"` + testfix.ChecklistID + `","text":"Keep me","done":false}]`
	var writes atomic.Int32
	proxy := proxyBefore(t, env, func(r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/metadata") {
			return false
		}
		writes.Add(1)
		assert.Equal(t, `"rev-1"`, r.Header.Get("If-Match"))
		return true
	}, func() {
		assert.NoError(t, postJSONExpectOK(t.Context(), fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, pid, ref),
			map[string]any{"actor": "peer", "patch": map[string]any{"checklist": json.RawMessage(competing)}}, `"rev-1"`))
	})
	_, _, err := runCLIAgainst(t, proxy, dir, "checklist", "add", ref, "Read report")
	assert.Equal(t, "revision_conflict", requireCLIError(t, err, ExitConfirm).Code)
	assert.Equal(t, int32(1), writes.Load())
	assert.JSONEq(t, competing, runCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistUnknownActionIsUsageError(t *testing.T) {
	dir := setupKataEnv(t)
	out, stderr, err := executeRootCapture(t, t.Context(), "--workspace", dir, "checklist", "check", "abc4", testfix.ChecklistID, "--agent")
	require.Error(t, err)
	assert.Equal(t, ExitUsage, exitCodeForErr(err, runEEntered))
	assert.Empty(t, out)
	assert.Contains(t, stderr, "usage")
	assert.Contains(t, stderr, "check")

	out, _, err = executeRootCapture(t, t.Context(), "--workspace", dir, "checklist")
	require.NoError(t, err)
	assert.Contains(t, out, "kata checklist")
}

func TestChecklistRemovedItem(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Check removal")
	const id = testfix.ChecklistID
	assert.NotContains(t, runCLI(t, env, dir, "show", ref), "checklist =")
	runCLI(t, env, dir, "meta", "set", ref, "checklist", `[{"id":"`+id+`","text":"Read","done":false}]`, "--json-value")
	runCLI(t, env, dir, "checklist", "remove", ref, id)
	_, stderr, err := runCLIAgainst(t, env.URL, dir, "checklist", "done", ref, id, "--agent")
	assert.Equal(t, kindNotFound, requireCLIError(t, err, ExitNotFound).Kind)
	assert.Contains(t, stderr, "not_found")
	assert.Contains(t, stderr, id)
	assert.Contains(t, runCLI(t, env, dir, "show", ref), "checklist = []")
}

func TestChecklistValidatesBeforeLookup(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	dir := setupKataEnv(t)
	for _, tc := range []struct{ action, value, message string }{
		{"add", "  ", "blank"},
		{"done", "01arz3ndektsv4rrffq69g5fav", "uppercase Crockford"},
	} {
		_, stderr, err := runCLIAgainst(t, server.URL, dir, "--project", "example-project", "checklist", tc.action, "abc4", tc.value)
		assert.Equal(t, kindValidation, requireCLIError(t, err, ExitValidation).Kind)
		assert.Contains(t, stderr, tc.message)
	}
	assert.Zero(t, calls.Load())
}

func TestChecklistShowMultipleItemsAndComments(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Review fixture")
	const first = testfix.ChecklistID
	const second = testfix.ChecklistSibling
	raw := `[{"id":"` + first + `","text":"First","done":false,"extra":"retained"},{"id":"` + second + `","text":"Second","done":true}]`
	runCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	runCLI(t, env, dir, "comment", ref, "--body", "Fixture comment")
	shown := runCLI(t, env, dir, "show", ref)
	assert.Contains(t, shown, "[ ] "+first+" First")
	assert.Contains(t, shown, "[x] "+second+" Second")
	assert.Contains(t, shown, `"extra":"retained"`)
	assert.Contains(t, shown, "Fixture comment")
}

// A successful add whose response was lost must be recoverable through show.
func TestChecklistShowRecoversOpaqueNumbers(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Review fixture")
	issue := testfix.LostChecklistAdd(t, map[string]any{"short_id": ref, "project_id": pid}, "1e400")
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s", pid, ref)
	proxy := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path && r.URL.Path != path+"/metadata" {
			return false
		}
		issue(w, r)
		return true
	})
	_, _, err := runCLIAgainst(t, proxy, dir, "checklist", "add", ref, "Third")
	require.Error(t, err)
	out, stderr, err := runCLIAgainst(t, proxy, dir, "--json", "show", ref)
	require.NoError(t, err, "%s", stderr)
	testfix.CheckRecoveredChecklist(t, []byte(out), "1e400")
}
