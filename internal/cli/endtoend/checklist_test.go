package endtoend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/metadata/metadataclient"
	"go.kenn.io/kata/internal/uid"
)

const checklistItemID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func TestChecklistActionsAndShow(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Prepare export")
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "context", "keep")
	out := realdaemon.RunCLI(t, env, dir, "--json", "checklist", "add", ref, "Review output", "--if-match", "rev-2")
	var patch struct {
		Issue  metadataclient.MetaIssueWire `json:"issue"`
		ItemID string                       `json:"item_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &patch))
	var items []struct{ ID, Text string }
	require.NoError(t, json.Unmarshal(patch.Issue.Metadata["checklist"], &items))
	require.Len(t, items, 1)
	id := items[0].ID
	require.True(t, uid.Valid(id))
	assert.Equal(t, id, patch.ItemID)
	assert.Equal(t, "Review output", items[0].Text)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", ref), "[ ] "+id+" Review output")

	agentEdit := realdaemon.RunCLI(t, env, dir, "--agent", "checklist", "done", ref, id)
	assert.Contains(t, agentEdit, "item_id="+id)
	realdaemon.RunCLI(t, env, dir, "checklist", "rename", ref, id, "Review logs")
	shown := realdaemon.RunCLI(t, env, dir, "show", ref)
	assert.Contains(t, shown, "--- checklist ---\nrevision: rev-5\n[x] "+id+" Review logs")
	assert.Contains(t, shown, "context = \"keep\"")
	assert.NotContains(t, shown, "checklist =")
	raw := realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "checklist")
	for _, agent := range []string{
		realdaemon.RunCLI(t, env, dir, "--agent", "show", ref),
		realdaemon.RunCLI(t, env, dir, "--agent", "next", "--full"),
	} {
		assert.Contains(t, agent, "Checklist:\n- id="+id+` done=true text="Review logs"`)
		assert.Contains(t, agent, "- key=checklist value="+cli.AgentValue(raw))
	}
	_, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "checklist", "remove", ref, id, "--if-match", "2")
	assert.Equal(t, "revision_conflict", clitest.RequireCLIError(t, err, cli.ExitConfirm).Code)
	assert.Contains(t, stderr, "revision conflict")

	realdaemon.RunCLI(t, env, dir, "checklist", "undone", ref, id)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", ref), "[ ] "+id+" Review logs")
	realdaemon.RunCLI(t, env, dir, "checklist", "remove", ref, id)
	assert.JSONEq(t, "[]", realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "checklist"))
	empty := realdaemon.RunCLI(t, env, dir, "--agent", "show", ref)
	assert.Contains(t, empty, "- key=checklist value=[]")
	assert.NotContains(t, empty, "Checklist:")
}

func TestChecklistRejectsAmbiguousItemAndBlankText(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Check inputs")
	const id = checklistItemID
	raw := fmt.Sprintf(`[{"id":%q,"text":"One","done":true},{"id":%q,"text":"Two","done":false}]`, id, id)
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	_, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "checklist", "remove", ref, id)
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, id)
	assert.Contains(t, stderr, "duplicate")
	_, _, err = realdaemon.RunCLIWithErr(t, env, dir, "checklist", "add", ref, "  ")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "text must not be blank")
	_, _, err = realdaemon.RunCLIWithErr(t, env, dir, "checklist", "add", ref, "New", "--if-match", " ")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "--if-match must not be blank; omit the flag to use the current revision")
	assert.JSONEq(t, raw, realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistGuardsSnapshotWithoutExplicitRevision(t *testing.T) {
	env, dir, pid, ref := realdaemon.SetupWorkspaceWithIssue(t, "Review export")
	const competing = `[{"id":"` + checklistItemID + `","text":"Keep me","done":false}]`
	var writes atomic.Int32
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	// Avoid adding X-Forwarded-For, which makes the daemon treat this as a remote write.
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/metadata") {
			writes.Add(1)
			assert.Equal(t, `"rev-1"`, r.Header.Get("If-Match"))
			assert.NoError(t, postJSONExpectOK(t.Context(), fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/metadata", env.URL, pid, ref), map[string]any{"actor": "peer", "patch": map[string]any{"checklist": json.RawMessage(competing)}}))
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	_, _, err = clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--workspace", dir, "checklist", "add", ref, "Read report")
	assert.Equal(t, "revision_conflict", clitest.RequireCLIError(t, err, cli.ExitConfirm).Code)
	assert.Equal(t, int32(1), writes.Load())
	assert.JSONEq(t, competing, realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "checklist"))
}

func TestChecklistRemovedItem(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Check removal")
	const id = checklistItemID
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "show", ref), "checklist =")
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "checklist", `[{"id":"`+id+`","text":"Read","done":false}]`, "--json-value")
	realdaemon.RunCLI(t, env, dir, "checklist", "remove", ref, id)
	_, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "checklist", "done", ref, id, "--agent")
	assert.Equal(t, cli.KindNotFound, clitest.RequireCLIError(t, err, cli.ExitNotFound).Kind)
	assert.Contains(t, stderr, "not_found")
	assert.Contains(t, stderr, id)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", ref), "checklist = []")
}

func TestChecklistKeepsSiblingsAndExtraFields(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Review fixture")
	const first = checklistItemID
	const second = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	raw := `[{"id":"` + first + `","text":"First","done":false,"extra":{"n":9007199254740993}},{"id":"` + second + `","text":"Second","done":true}]`
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "checklist", raw, "--json-value")
	realdaemon.RunCLI(t, env, dir, "comment", ref, "--body", "Fixture comment")
	shown := realdaemon.RunCLI(t, env, dir, "show", ref)
	assert.Contains(t, shown, "[ ] "+first+" First")
	assert.Contains(t, shown, "[x] "+second+" Second")
	assert.NotContains(t, shown, "checklist =")
	assert.Contains(t, shown, "Fixture comment")

	// 2^53+1 does not fit a float64, so a rounded write-back would change it.
	realdaemon.RunCLI(t, env, dir, "checklist", "done", ref, first)
	realdaemon.RunCLI(t, env, dir, "checklist", "undone", ref, second)
	want := `[{"id":"` + first + `","text":"First","done":true,"extra":{"n":9007199254740993}},{"id":"` + second + `","text":"Second","done":false}]`
	assert.Equal(t, want, strings.TrimSpace(realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "checklist")))
}
