package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestTeammateSessionSelection(t *testing.T) {
	for _, tc := range []struct {
		name, claude, thread, session string
		env, flag                     *string
		request, explicit             string
	}{
		{name: "plain terminal"},
		{name: "claude", claude: transcriptSessionOne, request: "claude"},
		{name: "thread", thread: transcriptSessionOne, request: "codex"},
		{name: "session", session: transcriptSessionOne, request: "codex"},
		{name: "two codex IDs", thread: transcriptSessionOne, session: transcriptSessionTwo, request: "codex"},
		{name: "mixed", claude: transcriptSessionOne, thread: transcriptSessionTwo},
		{name: "invalid", claude: "not-a-uuid"},
		{name: "invalid alias", thread: transcriptSessionOne, session: "bad"},
		{name: "environment", thread: transcriptSessionOne, env: new("worker"), request: "worker", explicit: "worker"},
		{name: "empty environment", thread: transcriptSessionOne, env: new("")},
		{name: "flag", thread: transcriptSessionOne, env: new("worker"), flag: new("reviewer"), request: "reviewer", explicit: "reviewer"},
		{name: "empty flag", thread: transcriptSessionOne, env: new("worker"), flag: new("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CODE_SESSION_ID", tc.claude)
			t.Setenv("CODEX_THREAD_ID", tc.thread)
			t.Setenv("CODEX_SESSION_ID", tc.session)
			if tc.env != nil {
				t.Setenv("KATA_TEAMMATE", *tc.env)
			}
			cmd := &cobra.Command{Use: "edit"}
			cmd.Flags().String("teammate", "", "")
			if tc.flag != nil {
				require.NoError(t, cmd.Flags().Set("teammate", *tc.flag))
			}
			cmd.SetContext(t.Context())
			handle, err := resolveTeammate(cmd)
			require.NoError(t, err)
			require.Equal(t, tc.explicit, handle)
			request, ok := selection.FromRequest(cmd.Context())
			require.True(t, ok)
			require.Equal(t, tc.request, request)
		})
	}
}

func TestTeammateInferenceScope(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", transcriptSessionOne)
	for _, tc := range []struct {
		command, want string
	}{
		{"daemon start", ""}, {"mcp serve", ""}, {"tui", ""},
		{"agent-hook contract", ""}, {"agent-contract-hook", ""},
		{"attention-hook", ""}, {"comment edit", "codex"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			cmd, rest, err := newRootCmd().Find(strings.Fields(tc.command))
			require.NoError(t, err)
			require.Empty(t, rest)
			cmd.SetContext(t.Context())
			_, err = resolveTeammate(cmd)
			require.NoError(t, err)
			request, ok := selection.FromRequest(cmd.Context())
			require.True(t, ok)
			require.Equal(t, tc.want, request)
		})
	}
}

func TestTeammateInferredContribution(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Session attribution")
	t.Setenv("CLAUDE_CODE_SESSION_ID", transcriptSessionOne)
	runCLIAs(t, env, dir, "alice", "edit", ref, "--title", "Edited title")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", transcriptSessionTwo)
	runCLIAs(t, env, dir, "alice", "comment", ref, "--body", "Reviewed the change")

	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	got := map[string]string{}
	for _, event := range events {
		if event.Type != "issue.updated" && event.Type != "issue.commented" {
			continue
		}
		var payload struct {
			AttributedTeammate string `json:"attributed_teammate"`
		}
		require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
		got[event.Type] = payload.AttributedTeammate
	}
	require.Equal(t, map[string]string{"issue.updated": "claude", "issue.commented": "codex"}, got)
	issue := fetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, issue.Comments, 1)
	require.Empty(t, issue.Comments[0].Teammate)
	t.Setenv("CODEX_THREAD_ID", "")
	require.Contains(t, runCLI(t, env, dir, "show", ref), "alice / codex: Reviewed the change")

	// A request from the inferred session still routes the answer to alice.
	t.Setenv("CODEX_THREAD_ID", transcriptSessionTwo)
	target := issue.Comments[0].UID
	runCLIAs(t, env, dir, "alice", "notify", ref, "--to", "bob", "--re", target, "--message", "Please check")
	runCLIAs(t, env, dir, "bob", "comment", ref, "--reply", target, "--body", "Checked the change")
	current, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	var slots map[string]notificationValue
	require.NoError(t, json.Unmarshal([]byte(current.Metadata), &slots))
	reply := slots[notificationMetadataKey("alice")]
	require.Equal(t, "bob", reply.From)
	require.Empty(t, reply.Teammate)
	require.NotContains(t, slots, notificationMetadataKey("alice/codex"))
}

func TestTeammateInterruptedCloseContribution(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		env        *string
	}{
		{"explicit", "reviewer-1", new("reviewer-1")},
		{"suppressed", "", new("")},
		{"inferred", "claude", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Retained close")
			t.Setenv("CLAUDE_CODE_SESSION_ID", transcriptSessionOne)
			if tc.env != nil {
				t.Setenv("KATA_TEAMMATE", *tc.env)
			}
			args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "retained-close"}
			// Recreate the committed-close / missing-followup state of an interrupted command.
			runCLI(t, env, dir, args...)
			t.Setenv("KATA_TEAMMATE", "new-worker")
			runCLI(t, env, dir, append(args, "--comment", "Recovered followup")...)
			events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
			require.NoError(t, err)
			var found bool
			for _, event := range events {
				if event.Type != "issue.commented" {
					continue
				}
				found = true
				var payload map[string]any
				require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
				require.Equal(t, tc.want, payload["attributed_teammate"])
				require.Equal(t, "new-worker", payload["teammate"], "explicit comment addressing remains main's")
			}
			require.True(t, found)
		})
	}
}

func TestTeammateOldDaemonMutation(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", transcriptSessionOne)
	var headers [][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.17.0"}`))
			return
		}
		if r.URL.Path == "/api/v1/projects/resolve" {
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
			return
		}
		if r.Method != http.MethodGet && strings.Contains(r.URL.Path, "/issues/") {
			headers = append(headers, r.Header.Values(selection.Header))
		}
		_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1"},"changed":true}`))
	}))
	defer server.Close()
	edit := func(t *testing.T, extra ...string) {
		t.Helper()
		args := append([]string{"--project", "example-project", "edit", "abc1", "--title", "Updated"}, extra...)
		_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), args...)
		require.NoError(t, err)
	}
	edit(t)
	edit(t, "--teammate", "")
	t.Run("empty environment", func(t *testing.T) {
		t.Setenv("KATA_TEAMMATE", "")
		edit(t)
	})
	t.Setenv(hooks.HookVersionEnv, "")
	edit(t)
	t.Setenv(hooks.HookVersionEnv, "1")
	edit(t)
	t.Setenv("KATA_TEAMMATE", "worker-1")
	edit(t)
	require.Equal(t, [][]string{{"codex"}, nil, nil, {"codex"}, nil, {"worker-1"}}, headers)
}

func TestTeammateInvalidResolutionFrozen(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	cmd := newRootCmd()
	cmd.SetContext(t.Context())
	first, firstErr := resolveTeammate(cmd)
	require.Error(t, firstErr)
	t.Setenv("KATA_TEAMMATE", "worker-2")
	second, secondErr := resolveTeammate(cmd)
	require.Equal(t, first, second)
	require.Same(t, firstErr, secondErr)
	handle, present := selection.FromRequest(cmd.Context())
	require.True(t, present)
	require.Equal(t, "bad/handle", handle)
}

// A retried close's follow-up shares the close event's contribution while its
// explicit comment identity stays independent.
func TestTeammateCloseFollowupContribution(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Close contribution")
	t.Setenv("KATA_TEAMMATE", "worker-1")
	args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused checks.", "--test", "go test ./internal/example", "--idempotency-key", "close-contribution"}
	runCLI(t, env, dir, args...)
	t.Setenv("KATA_TEAMMATE", "new-worker")
	runCLI(t, env, dir, append(args, "--comment", "Validation note")...)
	got := fetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, got.Comments, 1)
	require.Equal(t, "new-worker", got.Comments[0].Teammate)
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, event := range events {
		if event.Type != "issue.closed" && event.Type != "issue.commented" {
			continue
		}
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
		require.Equal(t, "worker-1", payload["attributed_teammate"], event.Type)
		seen[event.Type] = true
	}
	require.Equal(t, map[string]bool{"issue.closed": true, "issue.commented": true}, seen)
}

func TestTeammateInvalidDefaultAllowsNonIssueCommands(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	_, err := runCLICapture(t, env, dir, "projects", "rename", itoa(pid), "renamed-project")
	require.NoError(t, err)
	_, err = runCLICapture(t, env, dir, "tokens", "create", "--actor", "worker", "--expires-in", "1h")
	require.NoError(t, err)
}

func TestTeammateCloseFollowupMissingOrMalformedEvent(t *testing.T) {
	for _, mode := range []string{"missing", "malformed", "reused-missing"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Close with old response")
			t.Setenv("KATA_TEAMMATE", "worker-1")
			if mode == "reused-missing" {
				runCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "old-close")
			}
			var commentHeader string
			target, err := url.Parse(env.URL)
			require.NoError(t, err)
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target); r.Out.Header.Set("Accept-Encoding", "identity") }, ModifyResponse: func(resp *http.Response) error {
				if strings.HasSuffix(resp.Request.URL.Path, "/comments") {
					commentHeader = resp.Request.Header.Get(selection.Header)
				}
				if !strings.HasSuffix(resp.Request.URL.Path, "/actions/close") {
					return nil
				}
				var body map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					return err
				}
				if err := resp.Body.Close(); err != nil {
					return err
				}
				if mode == "missing" || mode == "reused-missing" {
					delete(body, "event")
					delete(body, "original_event")
				} else {
					body["event"] = map[string]any{"payload": "{"}
					delete(body, "original_event")
				}
				data, err := json.Marshal(body)
				if err != nil {
					return err
				}
				resp.Body = io.NopCloser(bytes.NewReader(data))
				resp.ContentLength = int64(len(data))
				resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
				return nil
			}}
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)
			_, _, err = executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "--workspace", dir, "close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "old-close", "--comment", "Follow-up")
			require.NoError(t, err)
			events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
			require.NoError(t, err)
			var found bool
			for _, event := range events {
				if event.Type == "issue.commented" {
					found = true
					if mode == "reused-missing" {
						require.Empty(t, commentHeader)
						require.Contains(t, event.Payload, `"attributed_teammate":""`)
					} else {
						require.Equal(t, "worker-1", commentHeader)
						require.Contains(t, event.Payload, `"attributed_teammate":"worker-1"`)
					}
				}
			}
			require.True(t, found)
		})
	}
}
