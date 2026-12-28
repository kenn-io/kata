package issuecmd

import (
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestTeammateSessionSelection(t *testing.T) {
	for _, tc := range []struct {
		name, claude, thread, session, pi string
		env, flag                         *string
		request, explicit                 string
	}{
		{name: "plain terminal"},
		{name: "claude", claude: transcriptSessionOne, request: "claude"},
		{name: "thread", thread: transcriptSessionOne, request: "codex"},
		{name: "session", session: transcriptSessionOne, request: "codex"},
		{name: "two codex IDs", thread: transcriptSessionOne, session: transcriptSessionTwo, request: "codex"},
		{name: "mixed", claude: transcriptSessionOne, thread: transcriptSessionTwo},
		{name: "pi and claude", pi: "pi-session", claude: transcriptSessionOne},
		{name: "pi and codex", pi: "pi-session", thread: transcriptSessionOne},
		{name: "pi and codex alias", pi: "pi-session", session: transcriptSessionOne},
		{name: "pi explicit environment", pi: "pi-session", thread: transcriptSessionOne, env: new("worker"), request: "worker", explicit: "worker"},
		{name: "pi explicit flag", pi: "pi-session", claude: transcriptSessionOne, flag: new("reviewer"), request: "reviewer", explicit: "reviewer"},
		{name: "invalid", claude: "not-a-uuid"},
		{name: "invalid alias", thread: transcriptSessionOne, session: "bad"},
		{name: "environment", thread: transcriptSessionOne, env: new("worker"), request: "worker", explicit: "worker"},
		{name: "empty environment", thread: transcriptSessionOne, env: new("")},
		{name: "flag", thread: transcriptSessionOne, flag: new("reviewer"), request: "reviewer", explicit: "reviewer"},
		{name: "empty flag", thread: transcriptSessionOne, flag: new("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CODE_SESSION_ID", tc.claude)
			t.Setenv("CODEX_THREAD_ID", tc.thread)
			t.Setenv("CODEX_SESSION_ID", tc.session)
			t.Setenv("PI_SESSION_ID", tc.pi)
			if tc.env != nil {
				t.Setenv("KATA_TEAMMATE", *tc.env)
			}
			cmd := &cobra.Command{Use: "edit"}
			cmd.Flags().String("teammate", "", "")
			if tc.flag != nil {
				require.NoError(t, cmd.Flags().Set("teammate", *tc.flag))
			}
			cmd.SetContext(t.Context())
			handle, err := cli.ResolveTeammate(cmd)
			require.NoError(t, err)
			require.Equal(t, tc.explicit, handle)
			request, ok := selection.FromRequest(cmd.Context())
			require.True(t, ok)
			require.Equal(t, tc.request, request)
		})
	}
}

func TestTeammateOldDaemonMutation(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", transcriptSessionOne)
	var headers [][]string
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"inferred", nil, []string{"codex"}},
		{"explicit", []string{"--teammate", "worker-1"}, []string{"worker-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(headers)
			args := append([]string{"--project", "example-project", "edit", "abc1", "--title", "Updated"}, tc.args...)
			_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
			require.NoError(t, err)
			require.Len(t, headers, before+1)
			require.Equal(t, tc.want, headers[before])
		})
	}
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

// A retried close can post the comment that an interrupted one did not. The
// comment then belongs to the teammate who closed the issue, which only the
// daemon's answer tells. Its explicit teammate stays the current one. A move
// between the attempts changes the project that the comment goes to.
func TestTeammateCloseFollowupContribution(t *testing.T) {
	event := func(payload string) *db.Event { return &db.Event{Type: "issue.closed", Payload: payload} }
	for _, tc := range []struct {
		name, want string
		projectID  int64
		edit       func(*api.MutationResponse)
	}{
		{"first close", "worker-1", fakeProjectID, func(r *api.MutationResponse) { r.Body.Event = event(`{"attributed_teammate":"worker-1"}`) }},
		{"retry", "worker-1", fakeProjectID, func(r *api.MutationResponse) {
			r.Body.Reused, r.Body.OriginalEvent = true, event(`{"attributed_teammate":"worker-1"}`)
		}},
		{"retry of a close without a teammate", "", fakeProjectID, func(r *api.MutationResponse) {
			r.Body.Reused, r.Body.OriginalEvent = true, event(`{"attributed_teammate":""}`)
		}},
		{"retry after a move", "worker-1", fakeTargetID, func(r *api.MutationResponse) {
			r.Body.Reused, r.Body.OriginalEvent = true, event(`{"attributed_teammate":"worker-1"}`)
			r.Body.Issue.ProjectID, r.Body.Issue.ShortID = fakeTargetID, "gabc4"
		}},
		// Older daemons may leave the event out, or send one that cannot be read.
		{"missing event", "new-worker", fakeProjectID, func(*api.MutationResponse) {}},
		{"malformed event", "new-worker", fakeProjectID, func(r *api.MutationResponse) { r.Body.Event = event("{") }},
		{"retry with a missing event", "", fakeProjectID, func(r *api.MutationResponse) { r.Body.Reused = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_TEAMMATE", "new-worker")
			d := newBoundFakeDaemon(t)
			respondProjects(d)
			var closed api.MutationResponse
			closed.Body.Issue = fakeStoredIssue("abc4", "Retained close")
			closed.Body.Changed = true
			tc.edit(&closed)
			closed.Body.Changed = !closed.Body.Reused
			d.Respond("POST "+fakeIssuePathIn(fakeProjectID, "abc4")+"/actions/close", closed)
			comments := fakeIssuePathIn(tc.projectID, closed.Body.Issue.UID) + "/comments"
			d.Respond("POST "+comments, api.CommentResponse{})
			d.Output("--as", "worker", "close", "abc4", "--done", "--message", "Implemented the requested behavior and ran focused tests.",
				"--test", "go test ./internal/example", "--idempotency-key", "retained-close", "--comment", "Recovered followup")
			sent := d.Request("POST", comments)
			assert.Equal(t, tc.want, sent.Header.Get(selection.Header))
			assert.Equal(t, "close-comment:retained-close", sent.Header.Get("Idempotency-Key"))
			assert.JSONEq(t, `{"actor":"worker","teammate":"new-worker","body":"Recovered followup"}`, string(sent.Body))
		})
	}
}

func TestTeammateCloseFollowupReportsAKeyConflict(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "implementer-3")
	d := newBoundFakeDaemon(t)
	var closed api.MutationResponse
	closed.Body.Issue, closed.Body.Reused = fakeStoredIssue("abc4", "Retry work"), true
	d.Respond("POST "+fakeIssuePathIn(fakeProjectID, "abc4")+"/actions/close", closed)
	d.RespondStatus("POST "+fakeIssuePathIn(fakeProjectID, closed.Body.Issue.UID)+"/comments", http.StatusConflict,
		fakeError(http.StatusConflict, "idempotency_mismatch", "key was used with a different fingerprint"))
	_, _, err := d.Run("close", "abc4", "--done", "--message", "Implemented the requested behavior and ran focused tests.",
		"--test", "go test ./internal/example", "--idempotency-key", "retained-close", "--comment", "check retries")
	require.ErrorContains(t, err, "different fingerprint")
	require.ErrorContains(t, err, "rerun the original kata close command with the same --idempotency-key")
}
