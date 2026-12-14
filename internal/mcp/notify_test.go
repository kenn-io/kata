package mcpserver

import (
	"encoding/json"
	"encoding/json/jsontext"
	"maps"
	"net/http"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// Typed sends and clears address one exact recipient.
func TestMCPNotifySendAndClearAgainstDaemon(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Review the adapter", "idempotency_key": "notify-create"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	args := map[string]any{"ref": ref, "to": " reviewer/worker ", "message": "Please review"}
	sent := callAdministrationTool(t, session, "kata_notify", args)
	require.Equal(t, true, sent["changed"])
	require.Equal(t, []any{"reviewer/worker"}, sent["recipients"])
	require.Equal(t, "example-agent", sent["event"].(map[string]any)["actor"])
	inbox := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "reviewer/worker"})
	require.Len(t, inbox["requests"], 1)
	request := inbox["requests"].([]any)[0].(map[string]any)
	require.Equal(t, "Please review", request["message"])
	cleared := callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "reviewer/worker", "clear": true})
	require.Equal(t, true, cleared["changed"])
	require.Empty(t, callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "reviewer/worker"})["requests"])
	cleared = callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "reviewer/worker", "clear": true})
	require.Equal(t, false, cleared["changed"])
}

func TestMCPNotifyValidation(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Validation", "idempotency_key": "validation-create"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	for _, tc := range []struct {
		name, want, without string
		args                map[string]any
	}{
		{"empty message", "message must be nonblank", "", map[string]any{"ref": ref, "to": "reviewer", "message": ""}},
		{"clear message", "not: validated against", "message", map[string]any{"ref": ref, "to": "reviewer", "clear": true, "message": "x"}},
		{"clear linked", "not: validated against", "re", map[string]any{"ref": ref, "to": "reviewer", "clear": true, "re": "c:abcdef"}},
		{"clear broadcast", "clear cannot", "", map[string]any{"ref": ref, "clear": true, "broadcast": true}},
		{"clear invalid recipient", "recipient", "", map[string]any{"ref": ref, "to": "review\ner", "clear": true}},
		{"if from without clear", "if_from requires", "", map[string]any{"ref": ref, "to": "reviewer", "message": "x", "if_from": "alice"}},
		{"null if from", "string", "", map[string]any{"ref": ref, "to": "reviewer", "clear": true, "if_from": nil}},
		{"blank if from", "if_from requires", "", map[string]any{"ref": ref, "to": "reviewer", "clear": true, "if_from": " "}},
		{"no replace clear", "no_replace cannot", "", map[string]any{"ref": ref, "to": "reviewer", "clear": true, "no_replace": true}},
		{"no replace broadcast", "no_replace cannot", "", map[string]any{"ref": ref, "broadcast": true, "message": "x", "no_replace": true}},
		{"forged sender", "additional properties", "", map[string]any{"ref": ref, "to": "reviewer", "message": "x", "from": "someone-else"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.without != "" {
				control := maps.Clone(tc.args)
				delete(control, tc.without)
				callAdministrationTool(t, session, "kata_notify", control)
			}
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_notify", Arguments: tc.args})
			if err != nil {
				require.Contains(t, err.Error(), tc.want)
				return
			}
			require.True(t, result.IsError)
			require.Contains(t, string(mustJSON(t, result.Content)), tc.want)
		})
	}
}

func TestMCPNotifyForwardsFieldsToDaemon(t *testing.T) {
	requests := make(chan map[string]any, 1)
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project")}})
		case "/api/v1/projects/1/issues/abc1/notifications":
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			requests <- body
			writeJSON(w, map[string]any{"issue": issueJSON(1, "spoke-project", "abc1"), "changed": false, "recipients": []string{"recipient"}})
		default:
			http.NotFound(w, r)
		}
	})
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker", Teammate: "default-worker", Version: "test"})
	for _, tc := range []struct {
		name  string
		args  map[string]any
		field string
		want  any
	}{
		{"startup", map[string]any{"to": "recipient"}, "teammate", "default-worker"},
		{"override", map[string]any{"to": "recipient", "teammate": "reviewer"}, "teammate", "reviewer"},
		{"suppressed", map[string]any{"to": "recipient", "teammate": ""}, "teammate", ""},
		{"linked", map[string]any{"to": "recipient", "re": "c:abcdef"}, "re", "c:abcdef"},
		{"broadcast", map[string]any{"broadcast": true}, "broadcast", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"ref": "abc1", "message": tc.name}
			maps.Copy(args, tc.args)
			callAdministrationTool(t, session, "kata_notify", args)
			body := <-requests
			require.Equal(t, tc.want, body[tc.field])
		})
	}
}

func TestMCPNotifyGuardsAgainstDaemon(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Guard requests", "idempotency_key": "notify-guards"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "worker", "message": "first"})
	callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "worker", "message": "replacement"})
	cleared := callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "worker", "clear": true, "if_from": "previous-sender"})
	require.Equal(t, false, cleared["changed"])
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_notify", Arguments: map[string]any{"ref": ref, "to": "worker", "message": "new request", "no_replace": true}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result.Content)), "notification_held")
	require.Contains(t, string(mustJSON(t, result.Content)), "example-agent")
	require.Contains(t, string(mustJSON(t, result.Content)), "replacement")
	inbox := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "worker"})
	require.Len(t, inbox["requests"], 1)
	require.Equal(t, "replacement", inbox["requests"].([]any)[0].(map[string]any)["message"])
	cleared = callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": ref, "to": "worker", "clear": true, "if_from": "example-agent"})
	require.Equal(t, true, cleared["changed"])
}

func TestMCPNotifyGuardConcurrentReplacement(t *testing.T) {
	patched := false
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project")}})
		case "/api/v1/projects/1/issues/abc1":
			issue := issueJSON(1, "spoke-project", "abc1")
			issue["metadata"] = map[string]any{notification.MetadataKey("worker"): map[string]any{"from": "alice", "message": "first"}}
			writeJSON(w, map[string]any{"issue": issue})
		case "/api/v1/projects/1/issues/abc1/metadata":
			patched = true
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			guard := body["guard"].(map[string]any)
			require.Equal(t, notification.MetadataKey("worker"), guard["key"])
			var expected map[string]any
			require.NoError(t, json.Unmarshal([]byte(guard["if_value"].(string)), &expected))
			require.Equal(t, "alice", expected["from"])
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"status": 409, "error": map[string]any{"code": "metadata_guard_failed", "message": "changed"}})
		default:
			http.NotFound(w, r)
		}
	})
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker", Version: "test"})
	result := callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": "abc1", "to": "worker", "clear": true, "if_from": "alice"})
	require.True(t, patched)
	require.Equal(t, false, result["changed"])
}

func TestMCPNotifyGuardHiddenConflict(t *testing.T) {
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.78.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project")}})
		case "/api/v1/projects/1/issues/abc1/notifications":
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"status": 409, "error": map[string]any{"code": "notification_held", "message": "request held"}})
		default:
			http.NotFound(w, r)
		}
	})
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker", Version: "test"})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_notify", Arguments: map[string]any{"ref": "abc1", "to": "worker", "message": "new", "no_replace": true}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	content := string(mustJSON(t, result.Content))
	require.Contains(t, content, "notification_held")
	require.NotContains(t, content, "from")
}

func TestMCPNotifyGuardPreservesRawNumber(t *testing.T) {
	session, store := newCoordinationSession(t)
	project, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Raw notification", Author: "importer"})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "importer", Patch: map[string]jsontext.Value{notification.MetadataKey("worker"): jsontext.Value(`{"from":"alice","message":"x","teammate":1.0}`)}})
	require.NoError(t, err)
	result := callAdministrationTool(t, session, "kata_notify", map[string]any{"ref": issue.ShortID, "to": "worker", "clear": true, "if_from": "alice"})
	require.Equal(t, true, result["changed"])
}

func TestMCPNotifyNoReplaceRequiresDaemonVersion(t *testing.T) {
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			writeJSON(w, map[string]any{"api_schema_version": "0.77.0"})
		case "/api/v1/projects":
			writeJSON(w, map[string]any{"projects": []any{projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project")}})
		default:
			http.NotFound(w, r)
		}
	})
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 1, ProjectName: "spoke-project", Actor: "worker", Version: "test"})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_notify", Arguments: map[string]any{"ref": "abc1", "to": "worker", "message": "new", "no_replace": true}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result.Content)), "requires daemon API 0.78.0")
}
