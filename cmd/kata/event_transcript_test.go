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
	for _, args := range [][]string{{"create", "A different finding"}, {"comment", ref, "-m", "Workspace"}, {"comment", "kata#" + ref, "-m", "Qualified"}} {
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
	for _, tc := range []struct {
		name, config, override, warning string
		attach                          bool
	}{
		{"default off", "", "", "", false},
		{"enabled", "", "true", "", true},
		{"old daemon", "", "auto", "0.135.0", false},
		{"opted out", "[close.transcript]\nenabled=true\n[close.transcript.project.example]\nenabled=false", "", "", false},
		{"no session", "[close.transcript.project.example]\nenabled='auto'", "", "", false},
		{"bound", "[close.transcript.project.example]\nenabled=true", "", "", true},
		{"failed lookup", "[close.transcript.project.example]\nenabled=true", "", "project unavailable", false},
		{"forced lookup", "[close.transcript.project.example]\nagentsview_url='https://example.test'", "true", "project unavailable", true},
		{"forced lookup old daemon", "[close.transcript.project.example]\nagentsview_url='https://example.test'", "true", "0.135.0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transcriptProjectConfig(t, tc.config)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.override)
			if tc.name == "no session" {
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
					if tc.name == "opted out" {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if strings.HasSuffix(tc.name, "old daemon") {
						_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.134.0"}`))
						return
					}
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.135.0"}`))
				case r.URL.Path == "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example"}}`))
				case (tc.name == "bound" || tc.name == "opted out") && r.URL.Path == "/api/v1/projects/1/issues/abc1":
					_, _ = w.Write([]byte(`{"issue":{"project_id":1,"short_id":"abc1"}}`))
				case r.Method == http.MethodGet:
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case strings.HasSuffix(r.URL.Path, "/comments"), strings.HasSuffix(r.URL.Path, "/issues"):
					if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
						t.Error(err)
					}
					_, _ = w.Write([]byte(`{"changed":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			for _, args := range [][]string{{"comment", "abc1", "-m", "Finding"}, {"create", "An issue"}} {
				if args[0] == "create" && strings.Contains(tc.name, "lookup") {
					continue
				}
				requests = nil
				sent = nil
				_, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append([]string{"--json", "--project", "example"}, args...)...)
				require.NoError(t, err)
				require.NotNil(t, sent)
				if tc.warning != "" {
					require.Contains(t, stderr, args[0]+": transcript:")
					require.Contains(t, stderr, tc.warning)
				} else {
					require.NotContains(t, stderr, "transcript:")
				}
				if tc.name == "opted out" || tc.name == "failed lookup" {
					require.NotContains(t, requests, "/api/v1/health")
				}
				if tc.name == "default off" || tc.name == "no session" {
					require.Len(t, requests, 1)
				}
				if tc.name == "bound" && args[0] == "comment" {
					require.Equal(t, float64(1), sent["transcript_project_id"])
				} else {
					require.NotContains(t, sent, "transcript_project_id")
				}
				if tc.attach {
					require.Equal(t, map[string]any{"agent": "codex", "session_id": transcriptSessionOne}, sent["transcript"])
				} else {
					require.NotContains(t, sent, "transcript")
				}
			}
		})
	}
}
