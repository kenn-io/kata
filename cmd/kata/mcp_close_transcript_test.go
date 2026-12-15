package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
)

func TestMCPServeCloseTranscript(t *testing.T) {
	setupKataEnv(t)
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_TRANSCRIPT_AGENT", "codex")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", transcriptSessionOne)
	path := filepath.Join(env.Home, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[close.transcript]
enabled = "auto"
agentsview_url = "https://archive.example"
`), 0600))
	send := linkedCreateSession(t, env.URL, "--all")
	// Settings belong to the server at startup, sessions to individual calls.
	require.NoError(t, os.WriteFile(path, []byte("[close.transcript]\nenabled = false\n"), 0600))
	closePayload := func(id int, title string, session map[string]any) map[string]any {
		t.Helper()
		ref := createIssue(t, env, project.ID, title)
		args := map[string]any{
			"ref": project.Name + "#" + ref, "reason": "done",
			"message":  "Implemented the example change and verified the result.",
			"evidence": []any{map[string]any{"type": "test", "command": "go test ./example"}},
		}
		if session != nil {
			args["transcript"] = session
		}
		result := send(id, "tools/call", map[string]any{"name": "kata_close", "arguments": args})
		require.NotEqual(t, true, result["isError"], "%v", result)
		event := result["structuredContent"].(map[string]any)["event"].(map[string]any)
		events, err := env.DB.EventsByUIDs(t.Context(), project.ID, []string{event["uid"].(string)})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, "issue.closed", events[0].Type)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
		return payload
	}
	explicit := closePayload(2, "Explicit session", map[string]any{"agent": "pi", "session_id": "session-1"})
	require.Equal(t, map[string]any{
		"agent": "pi", "session_id": "session-1", "url": "https://archive.example/sessions/pi/session-1",
	}, explicit["transcript"])
	require.NotContains(t, closePayload(3, "No session", nil), "transcript")
}
