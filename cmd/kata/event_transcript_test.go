package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventTranscriptProjectSelection(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Example work")
	team, err := env.DB.CreateProject(t.Context(), "team-project")
	require.NoError(t, err)
	transcriptProjectConfig(t, `[close.transcript]
enabled="auto"
[close.transcript.project.kata]
agentsview_url="https://workspace.example"
[close.transcript.project.team-project]
enabled=false
`)
	t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "")
	for _, args := range [][]string{{"create", "A different finding"}, {"comment", ref, "-m", "Workspace"}} {
		out := runCLI(t, env, dir, append([]string{"--json"}, args...)...)
		got := closeReceiptTranscript(t, out)
		require.NotNil(t, got)
		require.Equal(t, "https://workspace.example/sessions/codex/"+transcriptSessionOne, got.URL)
	}
	runCLI(t, env, dir, "move", ref, team.Name)
	for _, args := range [][]string{{"--project", team.Name, "create", "Other work"}, {"comment", "kata#" + ref, "-m", "After move"}} {
		out := runCLI(t, env, dir, append([]string{"--json"}, args...)...)
		require.Nil(t, closeReceiptTranscript(t, out))
	}
}

func TestEventTranscriptRequests(t *testing.T) {
	const projectOn = "[close.transcript.project.example]\nenabled=true"
	const projectURL = "[close.transcript.project.example]\nagentsview_url='https://example.test'"
	for _, tc := range []struct {
		name, config, override, warning     string
		oldDaemon, healthFails, lookupFails bool
		skipCreate, clearSession, attach    bool
		wantProjectID, wantRequests         int
		wantNoHealth                        bool
	}{
		{name: "default off", wantRequests: 1},
		{name: "enabled", override: "true", attach: true},
		{name: "health unavailable", override: "true", healthFails: true, warning: "daemon availability check failed"},
		{name: "old daemon", override: "auto", oldDaemon: true, warning: "0.147.0"},
		{name: "opted out", config: "[close.transcript]\nenabled=true\n[close.transcript.project.example]\nenabled=false", wantProjectID: 1},
		{name: "opted out old daemon", config: "[close.transcript]\nenabled=true\n[close.transcript.project.example]\nenabled=false", oldDaemon: true},
		{name: "opted out health unavailable", config: "[close.transcript]\nenabled=true\n[close.transcript.project.example]\nenabled=false", healthFails: true, skipCreate: true, warning: "daemon availability check failed"},
		{name: "no session", config: "[close.transcript.project.example]\nenabled='auto'", clearSession: true, wantRequests: 1},
		{name: "bound", config: projectOn, attach: true, wantProjectID: 1},
		{name: "failed lookup", config: projectOn, lookupFails: true, skipCreate: true, warning: "project unavailable", wantNoHealth: true},
		{name: "forced lookup", config: projectURL, override: "true", lookupFails: true, skipCreate: true, warning: "project unavailable", attach: true},
		{name: "forced lookup old daemon", config: projectURL, override: "true", lookupFails: true, skipCreate: true, oldDaemon: true, warning: "0.147.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transcriptProjectConfig(t, tc.config)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.override)
			if tc.clearSession {
				for _, key := range []string{"KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID", "CODEX_THREAD_ID"} {
					t.Setenv(key, "")
				}
			}
			var requests []string
			var sent map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path)
				switch {
				case r.URL.Path == "/api/v1/health":
					if tc.healthFails {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if tc.oldDaemon {
						_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.134.0"}`))
						return
					}
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.147.0"}`))
				case r.URL.Path == "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example"}}`))
				case !tc.lookupFails && r.URL.Path == "/api/v1/projects/1/issues/abc1":
					_, _ = w.Write([]byte(`{"issue":{"project_id":1,"short_id":"abc1"}}`))
				case r.Method == http.MethodGet:
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case strings.HasSuffix(r.URL.Path, "/comments"), strings.HasSuffix(r.URL.Path, "/issues"):
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Error(err)
					}
					if tc.oldDaemon {
						if _, unknown := sent["transcript_project_id"]; unknown {
							http.Error(w, "unknown field transcript_project_id", http.StatusBadRequest)
							return
						}
					}
					issue := map[string]any{"id": 2, "project_id": 1, "short_id": "abc1", "title": "An issue", "status": "open"}
					receipt := map[string]any{"changed": true, "issue": issue}
					kind, payload := "issue.created", map[string]any{"title": sent["title"]}
					if strings.HasSuffix(r.URL.Path, "/comments") {
						kind = "issue.commented"
						receipt["comment"] = map[string]any{"uid": "comment-1", "issue_id": 2, "body": sent["body"]}
						payload = map[string]any{"comment_uid": "comment-1", "body": sent["body"]}
					}
					if session, ok := sent["transcript"]; ok {
						payload["transcript"] = session
					}
					raw, err := json.Marshal(payload)
					if err != nil {
						t.Error(err)
						return
					}
					receipt["event"] = map[string]any{"uid": "event-1", "type": kind, "issue_short_id": "abc1", "payload": string(raw)}
					if err := json.NewEncoder(w).Encode(receipt); err != nil {
						t.Error(err)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			for _, args := range [][]string{{"comment", "abc1", "-m", "Finding"}, {"create", "An issue"}} {
				if args[0] == "create" && tc.skipCreate {
					continue
				}
				requests = nil
				sent = nil
				stdout, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append([]string{"--json", "--project", "example"}, args...)...)
				require.NoError(t, err)
				require.NotNil(t, sent)
				if tc.warning != "" {
					require.Contains(t, stderr, args[0]+": transcript:")
					require.Contains(t, stderr, tc.warning)
				} else {
					require.NotContains(t, stderr, "transcript:")
				}
				if tc.wantNoHealth {
					require.NotContains(t, requests, "/api/v1/health")
				}
				if tc.wantRequests != 0 {
					require.Len(t, requests, tc.wantRequests)
				}
				if tc.wantProjectID != 0 && args[0] == "comment" {
					require.Equal(t, float64(tc.wantProjectID), sent["transcript_project_id"])
				} else {
					require.NotContains(t, sent, "transcript_project_id")
				}
				got := closeReceiptTranscript(t, stdout)
				if tc.attach {
					require.NotNil(t, got)
					require.Equal(t, transcriptSessionOne, got.SessionID)
					require.Equal(t, map[string]any{"agent": "codex", "session_id": transcriptSessionOne}, sent["transcript"])
				} else {
					require.Nil(t, got)
					require.NotContains(t, sent, "transcript")
				}
			}
		})
	}
}
