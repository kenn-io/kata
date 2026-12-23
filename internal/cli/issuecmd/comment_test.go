package issuecmd

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestPostFollowupCommentFailureRecommendsSafeKeyedRetry(t *testing.T) {
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "temporary failure", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	err := cli.PostFollowupCommentWithKey(t.Context(), server.Client(), server.URL,
		1, "abc1", "example-agent", "finished work", "", "close-comment:close-request-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rerun the original kata close command with the same --idempotency-key")
}

func TestComment_MessageShorthandAppendsToIssue(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "x")

	realdaemon.RunCLI(t, env, dir, "comment", short, "-m", "looks good")

	issue := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_EditUpdatesExistingCommentByUID(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "x")
	realdaemon.RunCLI(t, env, dir, "comment", short, "--body", "token=leaked")
	issue := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	commentUID := issue.Comments[0].UID
	require.NotEmpty(t, commentUID)

	out := realdaemon.RunCLI(t, env, dir, "comment", "edit", short, commentUID, "--body", "[redacted]")
	assert.True(t, strings.Contains(out, "comment edited") || strings.Contains(out, "comment"))

	updated := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, commentUID, updated.Comments[0].UID)
	assert.Equal(t, "[redacted]", updated.Comments[0].Body)
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "show", short), "token=leaked")
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", short), commentUID)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "--agent", "show", short), "uid="+commentUID)
}

func TestComment_RelationshipFlagSuggestsEditCommentComposition(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"comment", "abc4", "--blocks", "d4ex")

	require.Error(t, err)
	assert.Contains(t, stderr, "kata comment does not support --blocks")
	assert.Contains(t, stderr, `kata edit abc4 --blocks d4ex --comment "..."`)
}

const fakeCommentUID = "01HZNQ7VFPK1XGD8R5MABCD4CM"

var commentPath = fakeNamedIssuePath("abc4", "/comments")

// --message is another name for --body, so the last of them wins.
func TestCommentSendsTheBody(t *testing.T) {
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("from `file`\nsecond line\n"), 0o600))
	for _, tc := range []struct {
		args        []string
		stdin, want string
	}{
		{[]string{"-m", "looks good"}, "", "looks good"},
		{[]string{"--message", "looks good"}, "", "looks good"},
		{[]string{"--body", "first", "--message", "second"}, "", "second"},
		{[]string{"--message", "third", "--body", "fourth"}, "", "fourth"},
		{[]string{"--body-file", bodyFile}, "", "from `file`\nsecond line"},
		{[]string{"--body-stdin"}, "from `stdin`\n", "from `stdin`"},
	} {
		t.Run(tc.args[0]+" "+tc.want, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondComment(t, d, commentPath, "")
			_, stderr, err := clitest.ExecuteRootCaptureWithInput(d.Context(), t, tc.stdin, append([]string{"comment", "abc4"}, tc.args...)...)
			require.NoError(t, err, stderr)
			assert.Equal(t, []string{tc.want}, commentBodies(t, d, commentPath))
		})
	}
}

// No case may send a comment. The fake daemon fails the test if one does.
func TestCommentRejectsAMissingOrSecondBody(t *testing.T) {
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("from file"), 0o600))
	const missing, second = "comment body is required", "must pass exactly one of"
	for _, command := range [][]string{{"comment", "abc4"}, {"comment", "edit", "abc4", fakeCommentUID}} {
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"--message", ""}, missing},
			{[]string{"--message", "x", "--body-file", bodyFile}, second},
			{[]string{"--message", "", "--body-file", bodyFile}, second},
			{[]string{"--message", "x", "--body-stdin"}, second},
			{[]string{"--message", "", "--body-stdin"}, second},
			{[]string{"--body", "a", "--message", "b", "--body-stdin"}, second},
		} {
			args := append(slices.Clone(command), tc.args...)
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				_, _, err := newBoundFakeDaemon(t).Run(args...)
				require.ErrorContains(t, err, tc.want)
			})
		}
	}
}

// A keyed retry of a stored comment reports that nothing was added.
func TestCommentOutput(t *testing.T) {
	for _, tc := range []struct {
		changed      bool
		human, agent string
	}{
		{true, "comment appended\n", "OK comment abc4\nIssue: abc4 \"Review task\"\nStatus: open\nComment: appended\n"},
		{false, "existing comment reused\n", "OK comment abc4 changed=false\nIssue: abc4 \"Review task\"\nStatus: open\nComment: existing comment reused\n"},
	} {
		t.Run(fmt.Sprintf("changed=%t", tc.changed), func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			issue := fakeIssue("abc4", "Review task")
			var response api.CommentResponse
			response.Body.Issue, response.Body.Changed, response.Body.Comment.UID = issue.Issue, tc.changed, fakeCommentUID
			if tc.changed {
				response.Body.Event = fakeEventWith(t, issue, nil)
			}
			d.Respond("POST "+commentPath, response)
			args := []string{"comment", "abc4", "-m", "Original note", "--idempotency-key", "note-1"}
			assert.Equal(t, tc.human, d.Output(args...))
			assert.Equal(t, tc.agent, d.Output(append([]string{"--agent"}, args...)...))
			var got api.CommentResponse
			require.NoError(t, json.Unmarshal([]byte(d.Output(append([]string{"--json"}, args...)...)), &got.Body))
			assert.Equal(t, tc.changed, got.Body.Changed)
			assert.Equal(t, tc.changed, got.Body.Event != nil)
			assert.Equal(t, fakeCommentUID, got.Body.Comment.UID)
		})
	}
}

func TestCommentEditSendsTheNewBody(t *testing.T) {
	d := newBoundFakeDaemon(t)
	path := fakeIssuePath("abc4", "/comments/"+fakeCommentUID)
	issue := fakeIssue("abc4", "Review task")
	var response api.CommentResponse
	response.Body.Issue, response.Body.Changed, response.Body.Event = issue.Issue, true, fakeEventWith(t, issue, nil)
	d.Respond("PATCH "+path, response)
	assert.Equal(t, "comment edited\n", d.Output("--as", "worker", "comment", "edit", "abc4", fakeCommentUID, "--message", "final"))
	var got api.EditCommentRequest
	d.Request(http.MethodPatch, path).Decode(t, &got.Body)
	assert.Equal(t, "worker", got.Body.Actor)
	assert.Equal(t, "final", got.Body.Body)
	assert.Equal(t, "OK comment abc4\nIssue: abc4 \"Review task\"\nStatus: open\nComment: edited\n",
		d.Output("--agent", "comment", "edit", "abc4", fakeCommentUID, "--body", "final"))
}
