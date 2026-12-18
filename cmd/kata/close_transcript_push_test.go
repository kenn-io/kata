package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const transcriptPushMessage = "Implemented the example behavior and ran the focused tests."

// isolatedPath replaces PATH with a directory holding only git, so no
// installed agentsview can read a real archive during a test.
func isolatedPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake agentsview is a POSIX shell script")
	}
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(git, filepath.Join(bin, "git")))
	t.Setenv("PATH", bin)
	return bin
}

// installFakeAgentsView puts an agentsview script on an isolated PATH that
// records its arguments, one per line, and exits with the given status.
func installFakeAgentsView(t *testing.T, exitCode int) string {
	t.Helper()
	bin := isolatedPath(t)
	calls := filepath.Join(bin, "calls")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
if [ %d -ne 0 ]; then
	echo "push: receiver rejected the bearer token (HTTP 401)" >&2
	exit %d
fi
echo '{"session_id":"x","agent":"codex","status":"created"}'
`, calls, exitCode, exitCode)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "agentsview"), []byte(script), 0o755)) //nolint:gosec // test fixture: fake agentsview needs the executable bit
	return calls
}

func pushCalls(t *testing.T, calls string) []string {
	t.Helper()
	data, err := os.ReadFile(calls) // #nosec G304 -- test temp file
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

const pushProjectConfig = `[close.transcript]
enabled = true
[close.transcript.project.kata]
agentsview_url = "https://team.example/archive"
push = true
`

func TestCloseTranscriptPush_SendsRecordedSession(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
	calls := installFakeAgentsView(t, 0)
	transcriptProjectConfig(t, pushProjectConfig+`push_token_file = "/secrets/team-token"`+"\n")

	out, stderr, err := runCLIWithErr(t, env, dir, "--json", "close", ref, "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example")
	require.NoError(t, err)
	require.NotNil(t, closeReceiptTranscript(t, out))
	assert.Equal(t, []string{
		"push", "codex:" + transcriptSessionOne, "--agent", "codex", "--to", "https://team.example/archive",
		"--token-file", "/secrets/team-token",
	}, pushCalls(t, calls))
	assert.Contains(t, stderr, "pushed the session to AgentsView")
}

// Claude Code archive IDs carry no agent prefix.
func TestCloseTranscriptPush_ClaudeArchiveID(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
	calls := installFakeAgentsView(t, 0)
	transcriptProjectConfig(t, pushProjectConfig)
	t.Setenv("KATA_TRANSCRIPT_AGENT", "claude")

	_, _, err := runCLIWithErr(t, env, dir, "close", ref, "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example")
	require.NoError(t, err)
	assert.Equal(t, []string{"push", transcriptSessionOne, "--agent", "claude", "--to", "https://team.example/archive"}, pushCalls(t, calls))
}

// A keyed retry returns the original event. When the project's URL and token
// changed since, the original receiver must not get the new token.
func TestCloseTranscriptPush_KeyedRetryAfterReceiverChange(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "same receiver", true: "receiver changed"}[moved], func(t *testing.T) {
			env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
			calls := installFakeAgentsView(t, 0)
			transcriptProjectConfig(t, pushProjectConfig)
			args := []string{"--json", "close", ref, "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example", "--idempotency-key", "push-retry"}
			_, _, err := runCLIWithErr(t, env, dir, args...)
			require.NoError(t, err)
			require.NoError(t, os.Remove(calls))
			config := pushProjectConfig + `push_token_file = "/secrets/moved-token"` + "\n"
			if moved {
				config = strings.Replace(config, "team.example/archive", "moved.example", 1)
			}
			transcriptProjectConfig(t, config)

			out, stderr, err := runCLIWithErr(t, env, dir, args...)
			require.NoError(t, err)
			assert.Contains(t, out, `"reused":true`)
			if moved {
				assert.Nil(t, pushCalls(t, calls))
				assert.Contains(t, stderr, "the recorded link names another AgentsView")
			} else {
				assert.Equal(t, []string{"push", "codex:" + transcriptSessionOne, "--agent", "codex", "--to", "https://team.example/archive", "--token-file", "/secrets/moved-token"}, pushCalls(t, calls))
			}
		})
	}
}

// A retry of a close that recorded no link has nothing to push to and says so.
func TestCloseTranscriptPush_KeyedRetryWithoutRecordedLink(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
	calls := installFakeAgentsView(t, 0)
	transcriptProjectConfig(t, "[close.transcript]\nenabled = true\n[close.transcript.project.kata]\nenabled = true\n")
	args := []string{"--json", "close", ref, "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example", "--idempotency-key", "push-no-link"}
	_, _, err := runCLIWithErr(t, env, dir, args...)
	require.NoError(t, err)
	transcriptProjectConfig(t, pushProjectConfig)

	out, stderr, err := runCLIWithErr(t, env, dir, args...)
	require.NoError(t, err)
	assert.Contains(t, out, `"reused":true`)
	assert.Nil(t, pushCalls(t, calls))
	assert.Contains(t, stderr, "the close recorded no session link")
}

func TestCloseTranscriptPush_FailureKeepsClose(t *testing.T) {
	for _, tc := range []struct {
		name    string
		install bool
		want    string
	}{
		{"push fails", true, "receiver rejected the bearer token (HTTP 401)"},
		{"CLI missing", false, "agentsview is not on PATH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
			if tc.install {
				installFakeAgentsView(t, 1)
			} else {
				isolatedPath(t)
			}
			transcriptProjectConfig(t, pushProjectConfig)

			out, stderr, err := runCLIWithErr(t, env, dir, "--json", "close", ref, "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example")
			require.NoError(t, err)
			got := closeReceiptTranscript(t, out)
			require.NotNil(t, got)
			assert.Equal(t, "https://team.example/archive/sessions/codex/"+transcriptSessionOne, got.URL)
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, "only the session link is recorded")
		})
	}
}

func TestCloseTranscriptPush_NeverUploads(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		noSession    bool
		fails        bool
	}{
		{name: "dry run", config: pushProjectConfig, args: []string{"--dry-run"}},
		{name: "rejected close", config: pushProjectConfig, fails: true},
		{name: "no session", config: pushProjectConfig, noSession: true},
		{name: "project without push", config: strings.Replace(pushProjectConfig, "push = true", "", 1)},
		{name: "project opted out", config: strings.Replace(pushProjectConfig, "push = true", "push = true\nenabled = false", 1)},
		{name: "unconfigured project", config: "[close.transcript]\nenabled = true\n[close.transcript.project.other]\nagentsview_url = \"https://team.example\"\npush = true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, _, ref := setupWorkspaceWithIssue(t, "Complete example work")
			calls := installFakeAgentsView(t, 0)
			transcriptProjectConfig(t, tc.config)
			if tc.noSession {
				clearTranscriptEnv(t)
			}
			message := transcriptPushMessage
			if tc.fails {
				message = "done"
			}
			args := append([]string{"close", ref, "--done", "--message", message, "--test", "go test ./internal/example"}, tc.args...)
			_, _, err := runCLIWithErr(t, env, dir, args...)
			if tc.fails {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Nil(t, pushCalls(t, calls))
		})
	}
}

// A daemon that predates project targets closes without the transcript, so
// nothing was recorded to push.
func TestCloseTranscriptPush_OlderDaemon(t *testing.T) {
	calls := installFakeAgentsView(t, 0)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	clearTranscriptEnv(t)
	t.Setenv("CODEX_THREAD_ID", transcriptSessionOne)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(strings.Replace(pushProjectConfig, "project.kata", "project.example-project", 1)), 0600))
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.51.0"}`))
		case "/api/v1/projects/1/issues/abc1":
			_, _ = w.Write([]byte(`{"issue":{"project_id":1,"short_id":"abc1"}}`))
		case "/api/v1/projects/1/issues/abc1/actions/close":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
			_, _ = w.Write([]byte(`{"changed":true,"event":{"type":"issue.closed","payload":"{}"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL),
		"--project", "example-project", "close", "abc1", "--done", "--message", transcriptPushMessage, "--test", "go test ./internal/example")
	require.NoError(t, err)
	assert.NotContains(t, sent, "transcript")
	assert.Contains(t, stderr, "skipping attachment")
	assert.Nil(t, pushCalls(t, calls))
}
