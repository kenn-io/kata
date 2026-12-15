package mcpserver

import (
	"encoding/json"
	"net/http"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
)

func TestCloseTranscriptValidation(t *testing.T) {
	session := connectTestServerWithOptions(t, Options{
		Client: inertTestClient(t), Scope: NewAllScope(), Actor: "worker", Version: "test",
	})
	for _, input := range []map[string]any{
		{"agent": "Bad Agent", "session_id": "session-1"},
		{"agent": "codex", "session_id": "not-a-uuid"},
		{"agent": "pi", "session_id": "../session"},
		{"agent": "pi", "session_id": "session-1", "url": "https://caller.example"},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_close", Arguments: map[string]any{
			"ref": "spoke-project#abc1", "reason": "done", "transcript": input,
			"message":  "Completed the example and verified it with the focused tests.",
			"evidence": []any{map[string]any{"type": "test", "command": "go test ./example"}},
		}})
		require.NoError(t, err)
		require.True(t, result.IsError, "%v", input)
	}
}

func TestCloseTranscriptRequest(t *testing.T) {
	optOut := config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, Project: map[string]config.CloseTranscriptTarget{
		"spoke-project": {Mode: new(config.CloseTranscriptOff)},
	}}
	fallback := config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, Project: map[string]config.CloseTranscriptTarget{
		"other-project": {Mode: new(config.CloseTranscriptOff)},
	}}
	done := CloseInput{
		Ref: "abc1", Reason: "done", Message: "Completed the example and verified it with the focused tests.",
		Evidence:   []Evidence{{Type: "test", Command: "go test ./example"}},
		Transcript: &CloseTranscriptInput{Agent: "pi", SessionID: "session-1"},
	}
	t.Run("blank retry key", func(t *testing.T) {
		h := toolHandlers{options: Options{Client: inertTestClient(t), Scope: NewAllScope(), Actor: "worker", CloseTranscript: optOut}}
		input := done
		input.Ref, input.IdempotencyKey = "spoke-project#abc1", " \t "
		_, _, err := h.close(t.Context(), nil, input)
		require.ErrorContains(t, err, "idempotency_key must not be blank")
	})

	noSession := done
	noSession.Transcript, noSession.IdempotencyKey = nil, "   "
	wontfix := CloseInput{
		Ref: "abc1", Reason: "wontfix", IdempotencyKey: "close-1",
		Message:  "Reviewed the example and documented why the work should stop here.",
		Evidence: []Evidence{}, Transcript: done.Transcript,
	}
	for _, tc := range []struct {
		name                    string
		input                   CloseInput
		cfg                     config.CloseTranscriptConfig
		version                 string
		wantSession, wantOptOut bool
	}{
		{name: "disabled", input: done},
		{name: "no evidence", input: wontfix, cfg: fallback},
		{name: "no transcript", input: noSession, cfg: optOut},
		{name: "global fallback", input: done, cfg: fallback, version: "0.51.0", wantSession: true},
		{name: "unkeyed opt-out", input: done, cfg: optOut, version: "0.52.0", wantOptOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			issue := issueJSON(1, "spoke-project", "abc1")
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case tc.version != "" && r.URL.Path == "/api/v1/health":
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": tc.version})
				case tc.version != "" && r.URL.Path == "/api/v1/projects/1/issues/abc1":
					writeJSON(w, map[string]any{"issue": issue})
				case r.URL.Path == "/api/v1/projects/1/issues/abc1/actions/close":
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Error(err)
					}
					writeJSON(w, map[string]any{"issue": issue, "changed": true, "event": closeRetryEventJSON()})
				default:
					t.Errorf("unexpected daemon request to %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			scope, err := NewBoundScope(ProjectIdentity{ID: 1, Name: "spoke-project"})
			require.NoError(t, err)
			h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker", CloseTranscript: tc.cfg}}
			_, _, err = h.close(t.Context(), nil, tc.input)
			require.NoError(t, err)
			require.NotNil(t, sent)
			if tc.input.IdempotencyKey != "" {
				require.Equal(t, "close-v1", sent["retry_protocol"])
			}
			if tc.wantSession {
				require.Equal(t, map[string]any{"agent": "pi", "session_id": "session-1"}, sent["transcript"])
			} else {
				require.NotContains(t, sent, "transcript")
			}
			if tc.wantOptOut {
				require.Equal(t, map[string]any{"project_id": float64(1), "record": false}, sent["transcript_selection"])
			} else {
				require.NotContains(t, sent, "transcript_selection")
			}
		})
	}
}

func TestCloseTranscriptCurrentProjectAndKeyedReplay(t *testing.T) {
	store, wrapped, _, source, target, _, issue := mcpFixedScopeFixture(t)
	mcpMoveOutside(t, store, source, target, issue)
	auto := config.CloseTranscriptAuto
	session := connectTestServerWithOptions(t, Options{
		Client: wrapped.client, Scope: NewAllScope(), Actor: "worker", Version: "test",
		CloseTranscript: config.CloseTranscriptConfig{Project: map[string]config.CloseTranscriptTarget{
			target.Name: {Mode: &auto, AgentsViewURL: "https://target.example"},
		}},
	})
	args := map[string]any{
		"ref": source.Name + "#" + issue.ShortID, "reason": "done", "idempotency_key": "session-close",
		"message":    "Completed the example and verified it with the focused tests.",
		"evidence":   []any{map[string]any{"type": "test", "command": "go test ./example"}},
		"transcript": map[string]any{"agent": "pi", "session_id": "session-1"},
	}
	first := callAdministrationTool(t, session, "kata_close", args)
	event := first["event"].(map[string]any)
	events, err := store.EventsByUIDs(t.Context(), target.ID, []string{event["uid"].(string)})
	require.NoError(t, err)
	require.Len(t, events, 1)
	var payload struct {
		Transcript map[string]string `json:"transcript"`
	}
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	require.Equal(t, "https://target.example/sessions/pi/session-1", payload.Transcript["url"])

	// The original session must still identify the retry in an opted-out project.
	current, err := store.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	mcpMoveOutside(t, store, target, source, current)
	retry := callAdministrationTool(t, session, "kata_close", args)
	require.Equal(t, true, retry["reused"])
	require.Equal(t, first["event"], retry["event"])

	args["transcript"] = map[string]any{"agent": "pi", "session_id": "another-session"}
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_close", Arguments: args})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.NotEmpty(t, result.Content)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "idempotency_mismatch")
}
