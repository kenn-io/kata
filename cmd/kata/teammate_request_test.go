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

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/testenv"
)

func TestTeammateResolutionFrozen(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "worker-1")
	cmd := newRootCmd()
	cmd.SetContext(t.Context())
	first, err := resolveTeammate(cmd)
	require.NoError(t, err)
	t.Setenv("KATA_TEAMMATE", "worker-2")
	second, err := resolveTeammate(cmd)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestTeammateCLIActionHistory(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "Attributed work")
	t.Setenv("KATA_TEAMMATE", "worker-1")
	runCLI(t, env, dir, "edit", ref, "--title", "Revised")
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	var found bool
	for _, event := range events {
		if event.Type == "issue.updated" {
			require.Contains(t, event.Payload, `"attributed_teammate":"worker-1"`)
			found = true
		}
	}
	require.True(t, found)
}

func TestTeammateInterruptedCloseContribution(t *testing.T) {
	for _, original := range []string{"reviewer-1", ""} {
		t.Run("original="+original, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Retained close")
			t.Setenv("KATA_TEAMMATE", original)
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
				if original == "" {
					require.NotContains(t, payload, "attributed_teammate")
				} else {
					require.Equal(t, original, payload["attributed_teammate"])
				}
				require.Equal(t, "new-worker", payload["teammate"], "explicit comment addressing remains main's")
			}
			require.True(t, found)
		})
	}
}

func TestTeammateOldDaemonMutation(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "worker-1")
	var writes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.17.0"}`))
			return
		}
		if r.URL.Path == "/api/v1/projects/resolve" {
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
			return
		}
		if r.Method != http.MethodGet {
			writes++
			require.Equal(t, "worker-1", r.Header.Get("X-Kata-Teammate"))
		}
		_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1"},"changed":true}`))
	}))
	defer server.Close()
	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "--project", "example-project", "edit", "abc1", "--title", "Updated")
	require.NoError(t, err)
	require.Equal(t, 1, writes)
}

func TestTeammateInvalidExplicitFlagClassification(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "Existing issue")
	_, err := runCLICapture(t, env, dir, "edit", ref, "--title", "Updated", "--teammate=bad/handle")
	ce := requireCLIError(t, err, ExitValidation)
	require.Equal(t, kindValidation, ce.Kind)
	require.Contains(t, ce.Message, "teammate")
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

// A dry close writes nothing, so a selected teammate leaves no comment or event.
func TestTeammateDryCloseWritesNothing(t *testing.T) {
	env, dir, pid, ref := setupWorkspaceWithIssue(t, "Dry-close contribution")
	t.Setenv("KATA_TEAMMATE", "worker-1")
	runCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the requested behavior and ran focused checks.", "--test", "go test ./internal/example", "--dry", "--comment", "Validation note")
	got := fetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Equal(t, "open", got.Issue.Status)
	require.Empty(t, got.Comments)
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	for _, event := range events {
		require.NotEqual(t, "issue.closed", event.Type)
		require.NotEqual(t, "issue.commented", event.Type)
	}
}

// A fresh close's follow-up shares the close event's contribution while its
// explicit comment identity stays independent.
func TestTeammateCloseFollowupContribution(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		name := "unkeyed"
		if keyed {
			name = "keyed"
		}
		t.Run(name, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Close contribution")
			t.Setenv("KATA_TEAMMATE", "worker-1")
			args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused checks.", "--test", "go test ./internal/example", "--comment", "Validation note"}
			if keyed {
				args = append(args, "--idempotency-key", "close-1")
			}
			runCLI(t, env, dir, args...)
			got := fetchIssueViaHTTPWithComments(t, env, pid, ref)
			require.Len(t, got.Comments, 1)
			require.Equal(t, "worker-1", got.Comments[0].Teammate)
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
		})
	}
}

// Invalid defaults cannot silently remove contribution from writes. Explicit values win.
func TestTeammateInvalidEnvironmentDefault(t *testing.T) {
	const closeMessage = "Implemented the requested behavior and ran focused tests."
	contribution := func(t *testing.T, env *testenv.Env, pid int64, eventType string) (string, bool) {
		t.Helper()
		events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
		require.NoError(t, err)
		for _, event := range events {
			if event.Type != eventType {
				continue
			}
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			value, present := payload["attributed_teammate"]
			text, _ := value.(string)
			return text, present
		}
		t.Fatalf("no %s event", eventType)
		return "", false
	}
	t.Run("consuming actions fail before writing", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args func(ref string) []string
		}{
			{"comment", func(ref string) []string { return []string{"comment", ref, "--body", "note"} }},
			{"create", func(string) []string { return []string{"create", "Another issue"} }},
			{"close comment", func(ref string) []string {
				return []string{"close", ref, "--done", "--message", closeMessage, "--test", "go test ./internal/example", "--comment", "note"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env, dir, pid, ref := setupWorkspaceWithIssue(t, "Invalid default")
				t.Setenv("KATA_TEAMMATE", "bad/handle")
				before, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
				require.NoError(t, err)
				_, err = runCLICapture(t, env, dir, tc.args(ref)...)
				ce := requireCLIError(t, err, ExitValidation)
				require.Equal(t, kindValidation, ce.Kind)
				after, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
				require.NoError(t, err)
				require.Len(t, after, len(before), "a rejected selection must not write")
			})
		}
	})
	t.Run("other writes reject invalid contribution", func(t *testing.T) {
		env, dir, pid, ref := setupWorkspaceWithIssue(t, "Invalid default")
		t.Setenv("KATA_TEAMMATE", "bad/handle")
		_, err := runCLICapture(t, env, dir, "show", ref)
		require.NoError(t, err)
		_, err = runCLICapture(t, env, dir, "edit", ref, "--title", "Retitled")
		require.ErrorContains(t, err, "teammate")
		events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
		require.NoError(t, err)
		for _, event := range events {
			require.NotEqual(t, "issue.updated", event.Type)
		}
	})
	t.Run("explicit selection overrides the invalid default", func(t *testing.T) {
		env, dir, pid, ref := setupWorkspaceWithIssue(t, "Invalid default")
		t.Setenv("KATA_TEAMMATE", "bad/handle")
		runCLI(t, env, dir, "edit", ref, "--title", "Retitled", "--teammate", "worker-1")
		value, present := contribution(t, env, pid, "issue.updated")
		require.True(t, present)
		require.Equal(t, "worker-1", value)
		runCLI(t, env, dir, "comment", ref, "--body", "note", "--teammate", "")
		got := fetchIssueViaHTTPWithComments(t, env, pid, ref)
		require.Len(t, got.Comments, 1)
		require.Empty(t, got.Comments[0].Teammate)
	})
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
	for _, mode := range []string{"missing", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid, ref := setupWorkspaceWithIssue(t, "Close with old response")
			t.Setenv("KATA_TEAMMATE", "worker-1")
			target, err := url.Parse(env.URL)
			require.NoError(t, err)
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target); r.Out.Header.Set("Accept-Encoding", "identity") }, ModifyResponse: func(resp *http.Response) error {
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
				if mode == "missing" {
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
					require.Contains(t, event.Payload, `"attributed_teammate":"worker-1"`)
				}
			}
			require.True(t, found)
		})
	}
}
