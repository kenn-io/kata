package issuecmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testenv"
)

const transcriptSessionOne = "00000000-0000-4000-8000-000000000001"
const transcriptSessionTwo = "00000000-0000-4000-8000-000000000002"

func TestCloseTranscript_OptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "Completed example work")
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("CODEX_THREAD_ID", transcriptSessionOne)
			t.Setenv("CODEX_SESSION_ID", transcriptSessionOne)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			t.Setenv("KATA_TRANSCRIPT_AGENT", "")
			t.Setenv("KATA_TRANSCRIPT_SESSION_ID", "")
			if enabled {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript]\nenabled = true\nagentsview_url = \"https://agentsview.example/archive/\"\n"), 0600))
			}
			payload, stderr := closeIssueWithEvidence(t, env, dir, ref)
			require.Empty(t, stderr)
			if enabled {
				assert.Equal(t, map[string]any{"agent": "codex", "session_id": transcriptSessionOne, "url": "https://agentsview.example/archive/sessions/codex/" + transcriptSessionOne}, payload["transcript"])
				// Readers retrieve the same provenance without keeping the close receipt.
				history := clitest.RunCLI(t, env, dir, "--json", "events", "--after", "0", "--limit", "100")
				var stream struct {
					Events []struct {
						Type    string         `json:"type"`
						Payload map[string]any `json:"payload"`
					} `json:"events"`
				}
				require.NoError(t, json.Unmarshal([]byte(history), &stream))
				var provenance any
				for _, event := range stream.Events {
					if event.Type == "issue.closed" {
						provenance = event.Payload["transcript"]
					}
				}
				assert.Equal(t, payload["transcript"], provenance)
			} else {
				assert.NotContains(t, payload, "transcript")
			}
		})
	}
}

// Precedence between the variable and the file is covered in internal/config;
// this case proves a real close attaches with no config file at all.
func TestCloseTranscript_EnabledEnvironmentWithoutConfigFile(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "Completed example work")
	t.Setenv("KATA_HOME", t.TempDir())
	for name, value := range map[string]string{
		"KATA_CLOSE_TRANSCRIPT_ENABLED": "true",
		"KATA_TRANSCRIPT_AGENT":         "omp",
		"KATA_TRANSCRIPT_SESSION_ID":    transcriptSessionOne,
		"CODEX_THREAD_ID":               "",
		"CODEX_SESSION_ID":              "",
		"CLAUDE_CODE_SESSION_ID":        "",
	} {
		t.Setenv(name, value)
	}
	payload, stderr := closeIssueWithEvidence(t, env, dir, ref)
	assert.Empty(t, stderr)
	assert.Equal(t, map[string]any{"agent": "omp", "session_id": transcriptSessionOne}, payload["transcript"])
}

// closeIssueWithEvidence closes ref through the daemon and returns the close
// event's payload and the command's stderr.
func closeIssueWithEvidence(t *testing.T, env *testenv.Env, dir, ref string) (map[string]any, string) {
	t.Helper()
	out, stderr, err := clitest.RunCLIWithErr(t, env, dir, "--json", "close", ref,
		"--done", "--message", "Implemented the example behavior and ran the focused tests.", "--test", "go test ./internal/example")
	require.NoError(t, err)
	var response struct {
		Event struct {
			Payload string `json:"payload"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(response.Event.Payload), &payload))
	return payload, stderr
}

func TestCloseTranscript_ContextAndOptionalLink(t *testing.T) {
	for _, tc := range []struct {
		name, id, thread, session, claude, pi, variables, base, wantID, agent, wantAgent, warning string
	}{
		{name: "no context", warning: "current session unavailable"},
		{name: "conflicting Codex context", thread: transcriptSessionOne, session: transcriptSessionTwo, warning: "ambiguous"},
		{name: "differently cased IDs for one agent", thread: "00000000-0000-4000-8000-00000000000a", session: "00000000-0000-4000-8000-00000000000A", warning: "ambiguous"},
		{name: "configured session", variables: `pi = "PI_SESSION_ID"`, pi: transcriptSessionTwo, wantID: transcriptSessionTwo, wantAgent: "pi"},
		{name: "invalid configured session names variable", variables: `pi = "PI_SESSION_ID"`, pi: "/private/session/chat.jsonl", warning: "PI_SESSION_ID"},
		{name: "default ignores unconfigured session", pi: transcriptSessionOne, warning: "current session unavailable"},
		{name: "equal aliases", wantAgent: "codex", thread: transcriptSessionOne, session: transcriptSessionOne, wantID: transcriptSessionOne},
		{name: "Claude Code context", wantAgent: "claude", claude: transcriptSessionOne, wantID: transcriptSessionOne},
		{name: "different agents with equal UUIDs", claude: transcriptSessionOne, thread: transcriptSessionOne, warning: "ambiguous"},
		{name: "ID without agent", id: transcriptSessionOne, warning: "current session unavailable or invalid; skipping attachment"},
		{name: "nested agent context", claude: transcriptSessionTwo, thread: transcriptSessionOne, warning: "ambiguous"},
		{name: "override resolves discovered conflict", pi: transcriptSessionOne, id: transcriptSessionOne, agent: "pi", wantAgent: "pi", claude: transcriptSessionTwo, thread: transcriptSessionTwo, wantID: transcriptSessionOne},
		{name: "session alias", wantAgent: "codex", session: transcriptSessionOne, wantID: transcriptSessionOne},
		{name: "no AgentsView integration", wantAgent: "codex", thread: transcriptSessionOne, wantID: transcriptSessionOne},
		{name: "bad link retains ID", wantAgent: "codex", thread: transcriptSessionOne, base: "https://user:secret@agentsview.example?token=secret", wantID: transcriptSessionOne, warning: "URL invalid"},
		{name: "agent without session skips discovery", claude: transcriptSessionOne, agent: "codex", warning: "current session unavailable or invalid; skipping attachment"},
		{name: "configured alias retains Claude agent", variables: `claude = "PI_SESSION_ID"`, pi: transcriptSessionOne, claude: transcriptSessionOne, wantID: transcriptSessionOne, wantAgent: "claude"},
		{name: "configured variable cannot hide built-in conflict", variables: `pi = "PI_SESSION_ID"`, pi: transcriptSessionOne, thread: transcriptSessionTwo, warning: "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			variables := ""
			if tc.variables != "" {
				variables = "[close.transcript.session_id_env]\n" + tc.variables + "\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript]\nenabled=true\nagentsview_url="+fmt.Sprintf("%q", tc.base)+"\n"+variables), 0600))
			for name, value := range map[string]string{"KATA_TRANSCRIPT_AGENT": tc.agent, "PI_SESSION_ID": tc.pi, "KATA_TRANSCRIPT_SESSION_ID": tc.id, "CODEX_THREAD_ID": tc.thread, "CODEX_SESSION_ID": tc.session, "CLAUDE_CODE_SESSION_ID": tc.claude} {
				t.Setenv(name, value)
			}
			cmd := &cobra.Command{}
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			ref, _, _ := prepareCloseTranscript(t.Context(), cmd, "", 0, cli.ResolvedIssueRef{}, false)
			if tc.wantID == "" {
				assert.Nil(t, ref)
			} else {
				require.NotNil(t, ref)
				assert.Equal(t, tc.wantID, ref.SessionID)
				assert.Equal(t, tc.wantAgent, ref.Agent)
				assert.Empty(t, ref.URL)
			}
			if tc.warning == "" {
				assert.Empty(t, stderr.String())
			} else {
				assert.Contains(t, stderr.String(), tc.warning)
			}
			assert.NotContains(t, stderr.String(), "secret")
			assert.NotContains(t, stderr.String(), "/private")
		})
	}
}

func TestCloseTranscript_DaemonCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, version, variable, agent, id string
		attach, project                    bool
	}{
		{"Codex on 0.26", "0.26.0", "CODEX_SESSION_ID", "codex", transcriptSessionOne, true, false},
		{"Claude on 0.33", "0.33.0", "CLAUDE_CODE_SESSION_ID", "claude", transcriptSessionOne, true, false},
		{"Pi on 0.33", "0.33.0", "PI_SESSION_ID", "pi", transcriptSessionOne, false, false},
		{"Pi on 0.34", "0.34.0", "PI_SESSION_ID", "pi", transcriptSessionOne, true, false},
		{"transcript before 0.26", "0.25.0", "CODEX_THREAD_ID", "codex", transcriptSessionOne, false, false},
		{"project on 0.51", "0.51.0", "CODEX_THREAD_ID", "codex", transcriptSessionOne, false, true},
		{"project on 0.52", "0.52.0", "CODEX_THREAD_ID", "codex", transcriptSessionOne, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			config := "[close.transcript]\nenabled = true\n"
			if tc.project {
				config += "[close.transcript.project.example-project]\nenabled = true\n"
			}
			if tc.agent == "pi" {
				config += "[close.transcript.session_id_env]\npi = \"PI_SESSION_ID\"\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600))
			for _, name := range []string{"CODEX_THREAD_ID", "PI_SESSION_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID"} {
				t.Setenv(name, "")
			}
			t.Setenv(tc.variable, tc.id)
			var sent map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
				case "/api/v1/health":
					_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, tc.version)
				case "/api/v1/projects/1/issues/abc1":
					_, _ = w.Write([]byte(`{"issue":{"project_id":1,"short_id":"abc1"}}`))
				case "/api/v1/projects/1/issues/abc1/actions/close":
					require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
					_, _ = w.Write([]byte(`{"changed":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			_, stderr, err := clitest.ExecuteRootCapture(t,
				clitest.ContextWithBaseURL(t.Context(), server.URL),
				"--project", "example-project", "close", "abc1", "--done",
				"--message", "Implemented the example behavior and ran the focused tests.",
				"--test", "go test ./internal/example")
			require.NoError(t, err)
			require.NotNil(t, sent)
			if tc.attach {
				expected := map[string]any{"agent": tc.agent, "session_id": tc.id}
				assert.Equal(t, expected, sent["transcript"])
				if tc.project {
					assert.Equal(t, map[string]any{"project_id": float64(1), "record": true}, sent["transcript_selection"])
				}
				assert.Empty(t, stderr)
			} else {
				assert.NotContains(t, sent, "transcript")
				assert.NotContains(t, sent, "transcript_selection")
				assert.Contains(t, stderr, "reports "+tc.version)
				assert.Contains(t, stderr, "skipping attachment")
			}
		})
	}
}

func TestCloseTranscript_UnconfiguredProjectOnOlderDaemon(t *testing.T) {
	for _, tc := range []struct {
		name, project, version              string
		lookupFailure, attach, selection    bool
		globalDisabled, overrideTrue, keyed bool
	}{
		{"unconfigured on 0.44", "other", "0.44.0", false, true, false, false, false, false},
		{"unconfigured on 0.52", "other", "0.52.0", false, true, true, false, false, false},
		{"unconfigured before transcript support", "other", "0.25.0", false, false, false, false, false, false},
		{"configured opt-out", "example-project", "0.44.0", false, false, false, false, false, false},
		{"unkeyed configured opt-out", "example-project", "0.52.0", false, false, true, false, false, false},
		{"lookup failure", "other", "0.44.0", true, false, false, false, false, false},
		{"global disabled", "other", "0.44.0", false, false, false, true, false, true},
		{"keyed global disabled on 0.52", "other", "0.52.0", false, true, true, true, false, true},
		{"process enables global", "other", "0.44.0", false, true, false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "")
			if tc.lookupFailure || tc.overrideTrue {
				t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "true")
			}
			t.Setenv("KATA_TRANSCRIPT_AGENT", "codex")
			t.Setenv("KATA_TRANSCRIPT_SESSION_ID", transcriptSessionOne)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`[close.transcript]
enabled = %t
agentsview_url = "https://global.example"
[close.transcript.project.%s]
enabled = %t
`, !tc.globalDisabled, tc.project, tc.globalDisabled)), 0600))
			var sent map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
				case "/api/v1/health":
					_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, tc.version)
				case "/api/v1/projects/1/issues/abc1":
					if tc.lookupFailure {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(`{"issue":{"project_id":1,"short_id":"abc1"}}`))
				case "/api/v1/projects/1/issues/abc1/actions/close":
					require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
					_, _ = w.Write([]byte(`{"changed":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			args := []string{"--project", "example-project", "close", "abc1", "--done", "--message", "Implemented the example behavior and ran the focused tests.", "--test", "go test ./internal/example"}
			if tc.keyed {
				args = append(args, "--idempotency-key", "example-key")
			}
			_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
			require.NoError(t, err)
			if tc.attach {
				expected := map[string]any{"agent": "codex", "session_id": transcriptSessionOne}
				if !tc.globalDisabled || tc.overrideTrue {
					expected["url"] = "https://global.example/sessions/codex/" + transcriptSessionOne
				}
				assert.Equal(t, expected, sent["transcript"])
			} else {
				assert.NotContains(t, sent, "transcript")
			}
			if tc.selection {
				assert.Contains(t, sent, "transcript_selection")
			} else {
				assert.NotContains(t, sent, "transcript_selection")
			}
		})
	}
}

func TestCloseTranscript_MalformedConfigurationNamesFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript\n"), 0600))
	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	ref, _, _ := prepareCloseTranscript(t.Context(), cmd, "", 0, cli.ResolvedIssueRef{}, false)
	assert.Nil(t, ref)
	assert.Contains(t, stderr.String(), filepath.Join(home, "config.toml"))
	assert.Contains(t, stderr.String(), "skipping attachment")
}

// clearTranscriptEnv blanks every variable that names a session or sets the mode.
func clearTranscriptEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"KATA_CLOSE_TRANSCRIPT_ENABLED", "CODEX_THREAD_ID", "CODEX_SESSION_ID",
		"CLAUDE_CODE_SESSION_ID", "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID",
	} {
		t.Setenv(name, "")
	}
}

// auto records a named session and stays quiet otherwise.
func TestCloseTranscript_AutoModes(t *testing.T) {
	for _, tc := range []struct {
		name, enabled, session, agent, warning string
		attach                                 bool
	}{
		{name: "auto records a valid session", enabled: "auto", session: transcriptSessionOne, attach: true},
		{name: "auto is quiet without a session", enabled: "auto"},
		{name: "auto warns when an agent is named without a session", enabled: "auto", agent: "codex", warning: "current session unavailable or invalid"},
		{name: "auto warns when the named session is invalid", enabled: "auto", session: "/private/session/chat.jsonl", warning: "CODEX_THREAD_ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			clearTranscriptEnv(t)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.enabled)
			t.Setenv("CODEX_THREAD_ID", tc.session)
			t.Setenv("KATA_TRANSCRIPT_AGENT", tc.agent)
			cmd := &cobra.Command{}
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			cfg, err := config.ReadCloseTranscriptConfig()
			require.NoError(t, err)
			ref := closeTranscript(cmd, cfg)
			if tc.attach {
				require.NotNil(t, ref)
				assert.Equal(t, "codex", ref.Agent)
				assert.Equal(t, tc.session, ref.SessionID)
			} else {
				assert.Nil(t, ref)
			}
			if tc.warning == "" {
				assert.Empty(t, stderr.String())
			} else {
				assert.Contains(t, stderr.String(), tc.warning)
				assert.NotContains(t, stderr.String(), "/private")
			}
		})
	}
}

// auto in a project entry behaves like auto globally; a project's true still
// asks for the warning, and a project's false never records. What a project
// records is covered through the close path in close_transcript_project_test.go.
func TestCloseTranscript_AutoPerProject(t *testing.T) {
	for _, tc := range []struct {
		name, config, session string
		warns                 bool
	}{
		{name: "global auto, no session", config: "[close.transcript]\nenabled=\"auto\"\n[close.transcript.project.team]\nenabled=\"auto\"\n"},
		{name: "project auto under global false, no session", config: "[close.transcript.project.team]\nenabled=\"auto\"\n"},
		{name: "project true, no session", config: "[close.transcript]\nenabled=\"auto\"\n[close.transcript.project.team]\nenabled=true\n", warns: true},
		{name: "project auto, session", config: "[close.transcript.project.team]\nenabled=\"auto\"\n", session: transcriptSessionOne},
		{name: "project false under global auto, session", config: "[close.transcript]\nenabled=\"auto\"\n[close.transcript.project.team]\nenabled=false\n", session: transcriptSessionOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			clearTranscriptEnv(t)
			t.Setenv("CODEX_THREAD_ID", tc.session)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0600))
			cfg, err := config.ReadCloseTranscriptConfig()
			require.NoError(t, err)
			cmd := &cobra.Command{}
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			ref := closeTranscript(cmd, cfg)
			if tc.session == "" {
				assert.Nil(t, ref)
				assert.Equal(t, tc.warns, stderr.Len() > 0, stderr.String())
				return
			}
			require.NotNil(t, ref)
			assert.Empty(t, stderr.String())
		})
	}
}

func TestCloseTranscript_NoProjectReadWithoutCandidate(t *testing.T) {
	for _, tc := range []struct{ name, config, agent, session string }{
		{"disabled", "[close.transcript]\nenabled=false\n[close.transcript.project.team]\nenabled=false\n", "codex", transcriptSessionOne},
		{"missing session", "[close.transcript]\nenabled=true\n[close.transcript.project.team]\nenabled=true\n", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "")
			for _, name := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CLAUDE_CODE_SESSION_ID"} {
				t.Setenv(name, "")
			}
			t.Setenv("KATA_TRANSCRIPT_AGENT", tc.agent)
			t.Setenv("KATA_TRANSCRIPT_SESSION_ID", tc.session)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.config), 0600))
			cmd := &cobra.Command{}
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			ref, selection, _ := prepareCloseTranscript(t.Context(), cmd, "", 0, cli.ResolvedIssueRef{}, false)
			assert.Nil(t, ref)
			assert.Nil(t, selection)
			assert.NotContains(t, stderr.String(), "project unavailable")
		})
	}
}
