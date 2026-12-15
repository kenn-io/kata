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
	client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected daemon request: %s", r.URL.Path)
		http.NotFound(w, r)
	})
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "worker", Version: "test"})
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

func TestCloseTranscriptCompatibility(t *testing.T) {
	const uuid = "01234567-89ab-cdef-0123-456789abcdef"
	off := config.CloseTranscriptOff
	global := config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn}
	selected := config.CloseTranscriptConfig{Mode: config.CloseTranscriptAuto, Project: map[string]config.CloseTranscriptTarget{
		"spoke-project": {AgentsViewURL: "https://archive.example"},
	}}
	optOut := config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, Project: map[string]config.CloseTranscriptTarget{
		"spoke-project": {Mode: &off},
	}}
	other := config.CloseTranscriptConfig{Mode: config.CloseTranscriptOn, Project: map[string]config.CloseTranscriptTarget{
		"other-project": {Mode: &off},
	}}
	for _, tc := range []struct {
		name, version, agent string
		cfg                  config.CloseTranscriptConfig
		attach, selection    bool
	}{
		{"disabled", "", "codex", config.CloseTranscriptConfig{}, false, false},
		{"before sessions", "0.25.0", "claude", global, false, false},
		{"native", "0.26.0", "codex", global, true, false},
		{"before other agents", "0.33.0", "pi", global, false, false},
		{"other agents", "0.34.0", "pi", global, true, false},
		{"before selection", "0.51.0", "pi", selected, false, false},
		{"global fallback", "0.51.0", "pi", other, true, false},
		{"selection", "0.52.0", "pi", selected, true, true},
		{"unkeyed opt-out", "0.52.0", "pi", optOut, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent map[string]any
			issue := issueJSON(1, "spoke-project", "abc1")
			client := reviewClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					if tc.version == "" {
						t.Error("disabled transcripts should not probe health")
					}
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": tc.version})
				case "/api/v1/projects/1/issues/abc1":
					writeJSON(w, map[string]any{"issue": issue})
				case "/api/v1/projects/1/issues/abc1/actions/close":
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Error(err)
					}
					writeJSON(w, map[string]any{"issue": issue, "changed": true, "event": closeRetryEventJSON()})
				default:
					http.NotFound(w, r)
				}
			})
			scope, err := NewBoundScope(ProjectIdentity{ID: 1, Name: "spoke-project"})
			require.NoError(t, err)
			h := toolHandlers{options: Options{Client: client, Scope: scope, Actor: "worker", CloseTranscript: tc.cfg}}
			_, _, err = h.close(t.Context(), nil, CloseInput{
				Ref: "abc1", Reason: "done", Message: "Completed the example and verified it with the focused tests.",
				Evidence:   []Evidence{{Type: "test", Command: "go test ./example"}},
				Transcript: &CloseTranscriptInput{Agent: tc.agent, SessionID: uuid},
			})
			require.NoError(t, err)
			require.NotNil(t, sent)
			if tc.attach {
				want := map[string]any{"agent": tc.agent, "session_id": uuid}
				if tc.selection {
					want["url"] = "https://archive.example/sessions/pi/" + uuid
				}
				require.Equal(t, want, sent["transcript"])
			} else {
				require.NotContains(t, sent, "transcript")
			}
			if tc.selection {
				require.Equal(t, map[string]any{"project_id": float64(1), "record": tc.attach}, sent["transcript_selection"])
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
	require.True(t, result.IsError, "changing the session must conflict even when the project opts out")
}
