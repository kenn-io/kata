package issuecmd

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

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestTeammateInterruptedCloseContribution(t *testing.T) {
	for _, original := range []string{"reviewer-1", ""} {
		t.Run("original="+original, func(t *testing.T) {
			env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Retained close")
			t.Setenv("KATA_TEAMMATE", original)
			args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "retained-close"}
			// Recreate the committed-close / missing-followup state of an interrupted command.
			clitest.RunCLI(t, env, dir, args...)
			t.Setenv("KATA_TEAMMATE", "new-worker")
			clitest.RunCLI(t, env, dir, append(args, "--comment", "Recovered followup")...)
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
				require.Equal(t, original, payload["attributed_teammate"])
				require.Equal(t, "new-worker", payload["teammate"], "explicit comment addressing remains main's")
			}
			require.True(t, found)
		})
	}
}

func TestTeammateOldDaemonMutation(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "worker-1")
	var headers []string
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
			headers = append(headers, r.Header.Get("X-Kata-Teammate"))
		}
		_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1"},"changed":true}`))
	}))
	defer server.Close()
	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--project", "example-project", "edit", "abc1", "--title", "Updated")
	require.NoError(t, err)
	require.Equal(t, []string{"worker-1"}, headers)
}

func TestTeammateInvalidResolutionFrozen(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	cmd := clitest.NewRootCmd()
	cmd.SetContext(t.Context())
	first, firstErr := cli.ResolveTeammate(cmd)
	require.Error(t, firstErr)
	t.Setenv("KATA_TEAMMATE", "worker-2")
	second, secondErr := cli.ResolveTeammate(cmd)
	require.Equal(t, first, second)
	require.Same(t, firstErr, secondErr)
	handle, present := selection.FromRequest(cmd.Context())
	require.True(t, present)
	require.Equal(t, "bad/handle", handle)
}

// A retried close's follow-up shares the close event's contribution while its
// explicit comment identity stays independent.
func TestTeammateCloseFollowupContribution(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Close contribution")
	t.Setenv("KATA_TEAMMATE", "worker-1")
	args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused checks.", "--test", "go test ./internal/example", "--idempotency-key", "close-contribution"}
	clitest.RunCLI(t, env, dir, args...)
	t.Setenv("KATA_TEAMMATE", "new-worker")
	clitest.RunCLI(t, env, dir, append(args, "--comment", "Validation note")...)
	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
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
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	_, err := clitest.RunCLICapture(t, env, dir, "projects", "rename", clitest.Itoa(pid), "renamed-project")
	require.NoError(t, err)
	_, err = clitest.RunCLICapture(t, env, dir, "tokens", "create", "--actor", "worker", "--expires-in", "1h")
	require.NoError(t, err)
}

func TestTeammateCloseFollowupMissingOrMalformedEvent(t *testing.T) {
	for _, mode := range []string{"missing", "malformed", "reused-missing"} {
		t.Run(mode, func(t *testing.T) {
			env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "Close with old response")
			t.Setenv("KATA_TEAMMATE", "worker-1")
			if mode == "reused-missing" {
				clitest.RunCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "old-close")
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
			_, _, err = clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--workspace", dir, "close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "old-close", "--comment", "Follow-up")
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
