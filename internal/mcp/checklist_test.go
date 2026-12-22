package mcpserver

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testfix"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestChecklistRoundTrip(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Review export", "idempotency_key": "checklist"})
	ref := created["issue"].(map[string]any)["ref"]
	add := map[string]any{"ref": ref, "action": "add", "text": "Read report"}
	first := callAdministrationTool(t, session, "kata_checklist", add)
	second := callAdministrationTool(t, session, "kata_checklist", add)
	id := second["item_id"]
	require.NotEmpty(t, id)
	require.NotEqual(t, id, first["item_id"])
	stale, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: map[string]any{
		"ref": ref, "action": "remove", "item_id": id, "revision": first["issue"].(map[string]any)["revision"],
	}})
	require.NoError(t, err)
	require.True(t, stale.IsError)
	assert.Contains(t, string(mustJSON(t, stale.Content)), "revision_conflict")
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "done", "item_id": id})
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "rename", "item_id": id, "text": "Review logs"})
	items := func() []any {
		shown := callAdministrationTool(t, session, "kata_show", map[string]any{"ref": ref})
		return shown["issue"].(map[string]any)["metadata"].(map[string]any)["checklist"].([]any)
	}
	require.Equal(t, []any{
		map[string]any{"id": first["item_id"], "text": "Read report", "done": false},
		map[string]any{"id": id, "text": "Review logs", "done": true},
	}, items())
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "undone", "item_id": id})
	require.Equal(t, false, items()[1].(map[string]any)["done"])
	callAdministrationTool(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "remove", "item_id": id})
	callToolError(t, session, "kata_checklist", map[string]any{"ref": ref, "action": "done", "item_id": id})
	require.Len(t, items(), 1)
}

func TestChecklistGuardsSnapshotAndPreservesFields(t *testing.T) {
	var writes atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects/42/issues/abc1/metadata", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"issue":{"short_id":"abc1","revision":7,"metadata":{"other":"keep","checklist":[{"id":"` + testfix.ChecklistID + `","text":"Read","done":false,"extra":{"n":9007199254740993}}]}}}`))
			return
		}
		writes.Add(1)
		assert.Equal(t, `"rev-7"`, r.Header.Get("If-Match"))
		assertChecklistDonePatch(t, r)
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"status":412,"error":{"code":"revision_conflict","message":"issue revision is 8"}}`))
	})
	session := connectTestServerWithClient(t, client)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: map[string]any{"ref": "abc1", "action": "done", "item_id": testfix.ChecklistID}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result.Content)), "revision_conflict")
	require.Equal(t, int32(1), writes.Load())
}

func assertChecklistDonePatch(t *testing.T, r *http.Request) {
	t.Helper()
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	var body map[string]any
	if assert.NoError(t, decoder.Decode(&body)) {
		item := map[string]any{
			"id": testfix.ChecklistID, "text": "Read", "done": true,
			"extra": map[string]any{"n": json.Number("9007199254740993")},
		}
		assert.Equal(t, map[string]any{"checklist": []any{item}}, body["patch"])
	}
}

func TestChecklistWithOpaqueOverflowMetadata(t *testing.T) {
	const items = `[{"id":"` + testfix.ChecklistID + `","text":"First","done":false},{"id":"` + testfix.ChecklistSibling + `","text":"Second","done":false}]`
	var writes atomic.Int32
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"issue":{"short_id":"abc1","revision":7,"metadata":{"custom":1e400,"checklist":` + items + `}}}`))
			return
		}
		writes.Add(1)
		assert.Equal(t, `"rev-7"`, r.Header.Get("If-Match"))
		var body struct{ Patch map[string]json.RawMessage }
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			assert.JSONEq(t, `[{"id":"`+testfix.ChecklistID+`","text":"First","done":true},{"id":"`+testfix.ChecklistSibling+`","text":"Second","done":false}]`, string(body.Patch["checklist"]))
		}
		_, _ = w.Write([]byte(`{"changed":true,"issue":{"short_id":"abc1","revision":8,"metadata":{"custom":1e400}}}`))
	})
	session := connectTestServerWithClient(t, client)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: map[string]any{"ref": "abc1", "action": "done", "item_id": testfix.ChecklistID}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, int32(1), writes.Load())
}

func TestChecklistInvalidArgumentsNameFieldBeforeLookup(t *testing.T) {
	session := connectTestServerWithClient(t, inertTestClient(t))
	for _, tc := range []struct {
		action string
		fields map[string]any
		want   string
	}{
		{"add", map[string]any{"text": "Read", "item_id": testfix.ChecklistID}, "item_id"},
		{"done", map[string]any{"item_id": testfix.ChecklistID, "text": "Read"}, "text"},
		{"add", map[string]any{"text": ""}, "blank"},
		{"rename", map[string]any{"item_id": testfix.ChecklistID, "text": "   "}, "blank"},
		{"remove", map[string]any{"item_id": "01arz3ndektsv4rrffq69g5fav"}, "uppercase Crockford"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			tc.fields["ref"], tc.fields["action"] = "abc1", tc.action
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_checklist", Arguments: tc.fields})
			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, tc.want)
		})
	}
}

func TestChecklistShowRecoversOpaqueNumbers(t *testing.T) {
	for _, tc := range []struct{ name, custom string }{{"finite", "3"}, {"overflow", "1e400"}} {
		t.Run(tc.name, func(t *testing.T) {
			client := checklistReadClient(t, testfix.LostChecklistAdd(t, issueJSON(42, "spoke-project", "abc1"), tc.custom))
			session := connectTestServerWithClient(t, client)
			callToolError(t, session, "kata_checklist", map[string]any{"ref": "abc1", "action": "add", "text": "Third"})
			for _, tool := range []string{"kata_show", "kata_brief"} {
				t.Run(tool, func(t *testing.T) {
					checkChecklistRecovery(t, session, tool, tc.custom)
				})
			}
		})
	}
}

func checklistReadClient(t *testing.T, issue http.HandlerFunc) *kataclient.Client {
	t.Helper()
	return reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			writeJSON(w, map[string]any{"api_schema_version": "0.28.0"})
			return
		}
		issue(w, r)
	})
}

func checkChecklistRecovery(t *testing.T, session *sdkmcp.ClientSession, tool, custom string) {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: map[string]any{"ref": "abc1"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result.Content))
	testfix.CheckRecoveredChecklist(t, []byte(result.Content[0].(*sdkmcp.TextContent).Text), custom)
	testfix.CheckRecoveredChecklist(t, mustJSON(t, result.StructuredContent), custom)
}
