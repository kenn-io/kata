package issuecmd

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/client"
)

func TestParseEvidenceFlags_RejectsEmptyDuplicateOf(t *testing.T) {
	_, err := parseEvidenceFlags([]string{"duplicate-of:"})
	require.Error(t, err)
}

func TestParseEvidenceFlags_RejectsEmptySupersededBy(t *testing.T) {
	_, err := parseEvidenceFlags([]string{"superseded-by:"})
	require.Error(t, err)
}

func TestParseEvidenceFlags_RejectsDuplicateReviewedPath(t *testing.T) {
	_, err := parseEvidenceFlags([]string{
		"reviewed-paths:internal/foo.go",
		"reviewed-paths:internal/foo.go",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate path")
}

func TestCloseCmd_HelpBannerNamesObligation(t *testing.T) {
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "close", "--help"))
	assert.Contains(t, out, "asserts that the work it describes is complete")
	assert.Contains(t, out, "do not close it")
	assert.Contains(t, out, "needs-review")
}

func TestParentReadyHint_QuotesRefAndCarriesDaemonSelection(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, ref, daemon, workspace, want string
		target                             client.ResolvedDaemon
	}{
		{
			name: "plain ref", ref: "kata#abc1", want: "parent kata#abc1 has no open children. Review it with kata show kata#abc1",
		},
		{
			name:      "explicit daemon and workspace",
			ref:       "My Project#abc1",
			daemon:    "work laptop",
			workspace: "my repo",
			want: "parent My Project#abc1 has no open children. Review it with kata show" +
				" --daemon 'work laptop' --workspace " + cli.ShellQuote(filepath.Join(cwd, "my repo")) + " 'My Project#abc1'",
		},
		{
			name: "default local daemon", ref: "kata#abc1",
			target: client.ResolvedDaemon{Source: client.DaemonSourceLocalRuntime, BaseURL: "http://127.0.0.1:7777"},
			want:   "parent kata#abc1 has no open children. Review it with kata show kata#abc1",
		},
		{
			name: "configured daemon name", ref: "kata#abc1",
			target: client.ResolvedDaemon{Source: client.DaemonSourceActiveDaemon, Name: "team", BaseURL: "https://daemon.example"},
			want:   "parent kata#abc1 has no open children. Review it with kata show --daemon team kata#abc1",
		},
		{
			name: "workspace server URL", ref: "kata#abc1",
			target: client.ResolvedDaemon{Source: client.DaemonSourceLocalConfig, BaseURL: "https://daemon.example"},
			want:   "parent kata#abc1 has no open children. Review it with kata show --workspace " + cli.ShellQuote(cwd) + " kata#abc1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Daemon, cli.Flags.Workspace = tc.daemon, tc.workspace
			cli.RecordCLIUseTarget(tc.target)
			t.Cleanup(func() { cli.UseTarget.Store(nil) })
			hint := parentReadyHint(tc.ref, nil)
			assert.Equal(t, "parent_ready", hint.Code)
			assert.Equal(t, tc.want, hint.Message)
		})
	}
}

const closeMessage = "Fixed the parser crash and ran the parser tests."

const closeReminder = "closing asserts this issue is complete; verify the message and evidence are specific to this issue."

var closePath = fakeIssuePath("abc4", "/actions/close")

// fakeClosed is the response to a close with reason done.
func fakeClosed(t *testing.T, evidence ...api.Evidence) api.MutationResponse {
	t.Helper()
	issue := fakeIssue("abc4", "test issue", func(i *api.IssueOut) { i.Status, i.ClosedReason = "closed", new("done") })
	return fakeMutationWith(t, issue, map[string]any{"evidence": evidence})
}

// fakeRepeatClosed is the daemon's answer to closing a closed issue: no change
// and no event.
func fakeRepeatClosed(t *testing.T) api.MutationResponse {
	t.Helper()
	repeat := fakeClosed(t)
	repeat.Body.Changed, repeat.Body.Event = false, nil
	return repeat
}

// sentClose returns the body of the only close request.
func sentClose(t *testing.T, d *clitest.FakeDaemon) api.CloseActionRequestBody {
	t.Helper()
	var got api.CloseActionRequestBody
	d.Request(http.MethodPost, closePath).Decode(t, &got)
	return got
}

func TestCloseSendsReasonMessageAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		name            string
		args            []string
		reason, message string
		evidence        []api.Evidence
	}{
		{
			"canonical flags", []string{"--reason", "done", "--message", closeMessage, "--evidence", "commit:abc1234"},
			"done", closeMessage, []api.Evidence{{Type: api.EvidenceCommit, SHA: "abc1234"}},
		},
		{
			"every repeated flag is its own item",
			[]string{
				"--done", "-m", closeMessage, "--pr", "https://example.com/pull/1", "--pr", "https://example.com/pull/2",
				"--commit", "abc1234", "--commit", "def5678", "--test", "go test ./a", "--test", "go test ./b",
			},
			"done", closeMessage, []api.Evidence{
				{Type: api.EvidenceCommit, SHA: "abc1234"},
				{Type: api.EvidenceCommit, SHA: "def5678"},
				{Type: api.EvidencePR, URL: "https://example.com/pull/1"},
				{Type: api.EvidencePR, URL: "https://example.com/pull/2"},
				{Type: api.EvidenceTest, Command: "go test ./a"},
				{Type: api.EvidenceTest, Command: "go test ./b"},
			},
		},
		{"no evidence", []string{"--wontfix", "--body", closeMessage}, "wontfix", closeMessage, nil},
		{"duplicate", []string{"--duplicate-of", "d4ex", "-m", closeMessage}, "duplicate", closeMessage, []api.Evidence{{Type: api.EvidenceDuplicateOf, IssueRef: "d4ex"}}},
		{"superseded", []string{"--superseded-by", "d4ex", "-m", closeMessage}, "superseded", closeMessage, []api.Evidence{{Type: api.EvidenceSupersededBy, IssueRef: "d4ex"}}},
		{
			"commas stay in one value",
			[]string{"--audit-no-change", "-m", "Read a, b, and c.", "--evidence", "no-change-audit:Reviewed schemas, queries, and migrations", "--reviewed", "a, b.go", "--reviewed", "c.go"},
			"audit-no-change", "Read a, b, and c.", []api.Evidence{
				{Type: api.EvidenceNoChangeAudit, Rationale: "Reviewed schemas, queries, and migrations"},
				{Type: api.EvidenceReviewedPaths, Paths: []string{"a, b.go", "c.go"}},
			},
		},
		{
			"external", []string{"--done", "-m", closeMessage, "--evidence", "external:arranged by email: calendar hold sent"},
			"done", closeMessage, []api.Evidence{{Type: api.EvidenceExternal, Account: "arranged by email: calendar hold sent"}},
		},
		// The daemon refuses an empty link. The command must not drop it, or the
		// close would pass on its other evidence.
		{
			"empty value", []string{"--done", "-m", closeMessage, "--commit", "abc1234", "--pr", ""},
			"done", closeMessage, []api.Evidence{{Type: api.EvidenceCommit, SHA: "abc1234"}, {Type: api.EvidencePR}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+closePath, fakeClosed(t))
			d.Output(append([]string{"--as", "worker", "close", "abc4"}, tc.args...)...)
			assert.Equal(t, api.CloseActionRequestBody{
				Actor: "worker", Reason: tc.reason, Message: tc.message, Evidence: tc.evidence,
			}, sentClose(t, d))
		})
	}
}

// These fail before the command looks for a daemon. Wrong reasons and evidence
// values are in TestErrorUsageCloseReasons of the commands package.
func TestCloseRejectsBadFlagsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"blank revision", []string{"--if-match", ""}, "--if-match must not be blank"},
		{"blank key", []string{"--idempotency-key", "   "}, "--idempotency-key must not be blank"},
		{"blank comment", []string{"--comment", "   "}, "--comment must not be empty"},
		{"same path in two forms", []string{"--reviewed", "internal/foo.go", "--evidence", "reviewed-paths:internal/foo.go"}, "duplicate path"},
		{"dry-run flags disagree", []string{"--dry-run=false", "--dry=true"}, "flag conflict: all occurrences of --dry-run and --dry must agree"},
		{"dry-run values disagree", []string{"--dry-run", "--dry-run=false"}, "flag conflict: all occurrences of --dry-run and --dry must agree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"close", "abc4", "--done", "-m", closeMessage, "--commit", "abc1234"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want)
		})
	}
	t.Run("same target in two forms", func(t *testing.T) {
		_, _, err := clitest.NewFakeDaemon(t).Run("close", "abc4", "--duplicate-of", "d4ex", "--evidence", "duplicate-of:d4ex", "-m", closeMessage)
		assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitUsage).Message, "flag conflict: duplicate evidence item duplicate-of:d4ex")
	})
}

func TestCloseAndReopenOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+closePath, fakeClosed(t,
		api.Evidence{Type: api.EvidenceCommit, SHA: "abc1234"},
		api.Evidence{Type: api.EvidenceExternal, Account: "arranged by email; calendar hold sent"}))
	reopenPath := fakeIssuePath("abc4", "/actions/reopen")
	d.Respond("POST "+reopenPath, fakeMutationWith(t, fakeIssue("abc4", "test issue"), nil))
	args := []string{"close", "abc4", "--done", "-m", closeMessage, "--commit", "abc1234"}

	assert.Equal(t, "example-project#abc4 test issue [closed]\nReminder: "+closeReminder+"\n", d.Output(args...))
	assert.Equal(t, "OK close example-project#abc4\nIssue: example-project#abc4 \"test issue\"\nStatus: closed\nReason: done\n"+
		"Evidence: commit:abc1234\nEvidence: \"external:arranged by email; calendar hold sent\"\nReminder: \""+closeReminder+"\"\n",
		d.Output(append([]string{"--agent"}, args...)...))
	assert.Equal(t, "example-project#abc4 test issue [open]\n", d.Output("reopen", "abc4"))
	assert.Equal(t, "OK reopen example-project#abc4\nIssue: example-project#abc4 \"test issue\"\nStatus: open\n", d.Output("--agent", "reopen", "abc4"))

	// A reopened issue keeps its owner, so the output names it.
	d = newBoundFakeDaemon(t)
	d.Respond("POST "+reopenPath, fakeMutationWith(t, fakeIssue("abc4", "test issue", func(i *api.IssueOut) { i.Owner = new("worker") }), nil))
	assert.Equal(t, "example-project#abc4 test issue [open] assigned to worker (no expiry)\n", d.Output("reopen", "abc4"))
	assert.Equal(t, "OK reopen example-project#abc4\nIssue: example-project#abc4 \"test issue\"\nStatus: open\nOwner: worker\nAssignment-Expires-On: never\n", d.Output("--agent", "reopen", "abc4"))
}

// A dry run changes nothing, so it must not leave its comment either. The fake
// daemon fails the test if one is sent.
func TestCloseDryRun(t *testing.T) {
	for _, flags := range [][]string{{"--dry"}, {"--dry-run", "--dry-run=true"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			args := append([]string{"close", "abc4", "--done", "-m", closeMessage, "--commit", "abc1234", "--comment", "finished"}, flags...)
			var response api.MutationResponse
			response.Body.Issue = fakeIssue("abc4", "test issue").Issue
			for _, tc := range []struct{ mode, stdout, stderr string }{
				{"human", "example-project#abc4 test issue [open]\n", "close: dry-run (no mutations will occur)\n"},
				{"agent", "OK close example-project#abc4 changed=false\nIssue: example-project#abc4 \"test issue\"\nStatus: open\n", ""},
			} {
				d := newBoundFakeDaemon(t)
				d.Respond("POST "+closePath, response)
				stdout, stderr, err := d.Run(append([]string{"--format", tc.mode}, args...)...)
				require.NoError(t, err)
				assert.Equal(t, tc.stdout, stdout)
				assert.Equal(t, tc.stderr, stderr)
				assert.True(t, sentClose(t, d).DryRun)
			}
		})
	}
}

func TestCloseOfAClosedIssueSaysNothingWasSaved(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			"message and evidence",
			[]string{"--teammate", "rex", "close", "abc4", "--done", "-m", closeMessage, "--test", "true"},
			"the message and evidence from this command were not saved. Unless an earlier close saved the message, add it with `" +
				printedCommand("kata comment --body '<message>' --as worker --teammate rex -- abc4",
					"& 'kata' 'comment' '--body' '<message>' '--as' 'worker' '--teammate' 'rex' '--' 'abc4'") + "`\n",
		},
		{
			"message only",
			[]string{"close", "abc4", "--wontfix", "-m", closeMessage},
			"the message from this command was not saved. Unless an earlier close saved the message, add it with `" +
				printedCommand("kata comment --body '<message>' --as worker -- abc4",
					"& 'kata' 'comment' '--body' '<message>' '--as' 'worker' '--' 'abc4'") + "`\n",
		},
		{"evidence only", []string{"close", "abc4", "--wontfix", "--evidence", "commit:abc1234"}, "the evidence from this command was not saved\n"},
		{"neither", []string{"close", "abc4", "--wontfix"}, "this command did not close it\n"},
		{
			"comment",
			[]string{"close", "abc4", "--wontfix", "--comment", "a note"},
			"this command did not close it\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondComment(t, d, fakeIssuePath("abc4", "/comments"), closePath)
			d.Respond("POST "+closePath, fakeRepeatClosed(t))

			stdout, stderr, err := d.Run(append([]string{"--as", "worker"}, tc.args...)...)

			require.NoError(t, err)
			assert.Equal(t, "example-project#abc4 test issue [closed]\n", stdout)
			assert.Equal(t, "Hint: abc4 was already closed, so "+tc.want, stderr)
		})
	}
}

func TestClosePrintsARefusal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, exit int
		refusal      api.ErrorEnvelope
		human, agent string
	}{
		{
			"open children", http.StatusConflict, cli.ExitConflict,
			fakeErrorHint("parent_has_open_children", "refusing — issue has 1 open children:\n  d4ex  Check labels\nClose children first, or scope this issue differently", "Close open children first: 'example-project#d4ex'"),
			"kata: refusing — issue has 1 open children:\n  d4ex  Check labels\nClose children first, or scope this issue differently\n",
			"ERR close conflict: refusing — issue has 1 open children:\nHint: Close open children first: 'example-project#d4ex'\n",
		},
		{
			"validation", http.StatusBadRequest, cli.ExitValidation, fakeErrorHint("validation", "evidence required for reason=done", ""),
			"kata: evidence required for reason=done\n", "ERR close validation: evidence required for reason=done\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.RespondStatus("POST "+closePath, tc.status, tc.refusal)
			args := []string{"close", "abc4", "--done", "-m", closeMessage, "--test", "true", "--comment", "finished"}
			for _, output := range []struct{ mode, want string }{{"human", tc.human}, {"agent", tc.agent}} {
				stdout, stderr, err := clitest.ExecuteRootCapture(t, d.Context(), append([]string{"--format", output.mode}, args...)...)
				_ = clitest.RequireCLIError(t, err, tc.exit)
				assert.Empty(t, stdout)
				assert.Equal(t, output.want, stderr)
			}
		})
	}
}

func TestCloseRetrySendsItsHeadersAndPrintsTheReceipt(t *testing.T) {
	d := newBoundFakeDaemon(t)
	receipt := fakeClosed(t)
	receipt.Body.OriginalEvent, receipt.Body.Event = receipt.Body.Event, nil
	receipt.Body.Changed, receipt.Body.Reused = false, true
	d.Respond("POST "+closePath, receipt)
	args := []string{"close", "abc4", "--done", "-m", closeMessage, "--test", "go test ./cmd/kata", "--idempotency-key", "close-request-1", "--if-match", "1"}

	out := d.Output(append([]string{"--json"}, args...)...)
	sent := d.Request(http.MethodPost, closePath)
	assert.Equal(t, "close-request-1", sent.Header.Get("Idempotency-Key"))
	assert.Equal(t, `"rev-1"`, sent.Header.Get("If-Match"))
	assert.Equal(t, api.CloseRetryProtocol, sentClose(t, d).RetryProtocol)
	var got api.MutationResponse
	require.NoError(t, json.Unmarshal([]byte(out), &got.Body))
	assert.False(t, got.Body.Changed)
	assert.True(t, got.Body.Reused)
	assert.Equal(t, receipt.Body.OriginalEvent, got.Body.OriginalEvent)

	_, stderr, err := d.Run(args...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, "already closed")

	assert.Equal(t, "OK close example-project#abc4 reused=true changed=false\nIssue: example-project#abc4 \"test issue\"\nStatus: closed\nReason: done\n",
		d.Output(append([]string{"--agent"}, args...)...))
}

func TestCloseAndReopenPostTheirComment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	comments := fakeIssuePath("abc4", "/comments")
	respondComment(t, d, comments, closePath)
	d.Respond("POST "+closePath, fakeClosed(t))
	d.Output("close", "abc4", "--done", "-m", closeMessage, "--commit", "abc1234", "--comment", "follow-up note")
	assert.Equal(t, []string{"follow-up note"}, commentBodies(t, d, comments))
	assert.Empty(t, d.Request(http.MethodPost, comments).Header.Values("Idempotency-Key"))

	d = newBoundFakeDaemon(t)
	reopenPath := fakeIssuePath("abc4", "/actions/reopen")
	respondComment(t, d, comments, reopenPath)
	d.Respond("POST "+reopenPath, fakeMutationWith(t, fakeIssue("abc4", "test issue"), nil))
	d.Output("reopen", "abc4", "--comment", "regressed")
	assert.Equal(t, []string{"regressed"}, commentBodies(t, d, comments))
}

// The comment is a second request, so it can fail after the close. A retry must
// send it again with the same key, to the issue in the project it is in now.
func TestCloseRetrySendsTheCommentWithTheSameKey(t *testing.T) {
	for _, project := range []int64{fakeProjectID, otherProjectID} {
		t.Run(fmt.Sprintf("project %d", project), func(t *testing.T) {
			d := newTwoProjectFakeDaemon(t)
			respondOtherProject(d)
			first := fakeClosed(t)
			uid := first.Body.Issue.UID
			receipt := first
			receipt.Body.Issue.ProjectID = project
			receipt.Body.OriginalEvent, receipt.Body.Event = first.Body.Event, nil
			receipt.Body.Changed, receipt.Body.Reused = false, true
			d.Handle("POST "+closePath, func(w http.ResponseWriter, _ *http.Request) {
				if len(d.Requests(http.MethodPost, closePath)) == 1 {
					clitest.WriteJSON(w, http.StatusOK, first.Body)
				} else {
					clitest.WriteJSON(w, http.StatusOK, receipt.Body)
				}
			})
			d.Handle("POST /api/v1/projects/{project}/issues/{ref}/comments", func(w http.ResponseWriter, _ *http.Request) {
				if len(d.Requests(http.MethodPost, closePath)) == 1 {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				} else {
					clitest.WriteJSON(w, http.StatusOK, api.CommentResponse{}.Body)
				}
			})
			args := []string{"close", "abc4", "--done", "-m", closeMessage, "--test", "true", "--comment", "completed", "--idempotency-key", "retry-1"}

			_, _, err := d.Run(args...)
			require.ErrorContains(t, err, "rerun the original kata close command with the same --idempotency-key")
			d.Output(args...)

			paths := []string{fakeIssuePath(uid, "/comments"), fmt.Sprintf("/api/v1/projects/%d/issues/%s/comments", project, uid)}
			for i, path := range paths {
				sent := d.Requests(http.MethodPost, path)
				require.NotEmpty(t, sent, path)
				last := sent[len(sent)-1]
				assert.Equal(t, []string{"close-comment:retry-1"}, last.Header.Values("Idempotency-Key"), "attempt %d", i+1)
				assert.Contains(t, commentBodies(t, d, path), "completed")
			}
			if project == fakeProjectID {
				assert.Len(t, d.Requests(http.MethodPost, paths[0]), 2)
			}
		})
	}
}

type failingHintWriter struct{}

func (failingHintWriter) Write([]byte) (int, error) { return 0, errors.New("stderr unavailable") }

// The close is done when the hint or the comment fails, so neither failure may
// hide the other result.
func TestCloseCommentAndHintFailures(t *testing.T) {
	const hint = "Hint: parent example-project#d4ex has no open children. Review it with kata show"
	run := func(t *testing.T, commentStatus, graphStatus int, stderr io.Writer, flags ...string) error {
		d := newBoundFakeDaemon(t)
		response := fakeClosed(t)
		parent := fakeIssue("d4ex", "Parent")
		response.Body.ParentReady = &api.IssueRef{UID: parent.UID, ShortID: parent.ShortID, QualifiedID: parent.QualifiedID}
		d.Respond("POST "+closePath, response)
		comments := fakeIssuePath(response.Body.Issue.UID, "/comments")
		d.RespondStatus("POST "+comments, commentStatus, api.CommentResponse{})
		graph := fakeIssuePath(parent.UID, "/graph")
		d.RespondStatus("GET "+graph, graphStatus, api.ReachableGraphResponse{})
		clitest.ResetFlags(t)
		cmd := clitest.NewRootCmd()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(stderr)
		cmd.SetArgs(append([]string{"close", "abc4", "--done", "-m", closeMessage, "--commit", "abc1234", "--comment", "follow-up note", "--idempotency-key", "close-child"}, flags...))
		cmd.SetContext(d.Context())
		err := cmd.Execute()
		assert.Equal(t, []string{"follow-up note"}, commentBodies(t, d, comments))
		if len(flags) == 0 {
			d.Request(http.MethodGet, graph)
		} else {
			assert.Contains(t, stdout.String(), "abc4")
		}
		return err
	}
	t.Run("none", func(t *testing.T) {
		var stderr bytes.Buffer
		require.NoError(t, run(t, http.StatusOK, http.StatusOK, &stderr))
		assert.Contains(t, stderr.String(), hint)
	})
	t.Run("graph", func(t *testing.T) {
		var stderr bytes.Buffer
		require.NoError(t, run(t, http.StatusOK, http.StatusServiceUnavailable, &stderr))
		assert.Contains(t, stderr.String(), hint)
	})
	t.Run("stderr", func(t *testing.T) {
		require.ErrorContains(t, run(t, http.StatusOK, http.StatusOK, failingHintWriter{}), "stderr unavailable")
	})
	t.Run("comment", func(t *testing.T) {
		var stderr bytes.Buffer
		require.ErrorContains(t, run(t, http.StatusServiceUnavailable, http.StatusOK, &stderr), "appending --comment failed")
		assert.Contains(t, stderr.String(), hint)
	})
	t.Run("quiet comment", func(t *testing.T) {
		require.ErrorContains(t, run(t, http.StatusServiceUnavailable, http.StatusOK, io.Discard, "--quiet"), "appending --comment failed")
	})
}
