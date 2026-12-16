package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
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
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	raw := fmt.Sprintf(`[{"id":%q,"text":"One","done":true},{"id":%q,"text":"Two","done":false}]`, id, id)
	runCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	_, stderr, err := runCLIWithErr(t, env, dir, "checklist", "remove", ref, id)
	requireCLIError(t, err, ExitValidation)
	assert.Contains(t, stderr, "duplicate")
	_, _, err = runCLIWithErr(t, env, dir, "checklist", "add", ref, "  ")
	requireCLIError(t, err, ExitValidation)
	_, _, err = runCLIWithErr(t, env, dir, "checklist", "add", ref, "New", "--if-match", " ")
	requireCLIError(t, err, ExitValidation)
	assert.JSONEq(t, raw, runCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistGuardsSnapshotWithoutExplicitRevision(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Review export")
	const competing = `[{"id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","text":"Keep me","done":false}]`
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
