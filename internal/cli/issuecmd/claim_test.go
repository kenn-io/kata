package issuecmd

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestClaim_HelpOmitsWorkAttention(t *testing.T) {
	help := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "claim", "--help"))
	assert.NotContains(t, help, "work.attention")
}

func TestClaim_Success(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)

	// Create an unowned issue
	issue := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "test claim")

	// Claim it as agent1
	clitest.ResetFlags(t)
	out := realdaemon.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	// Should confirm claim
	require.Contains(t, out, issue.ShortID)
	require.Contains(t, out, "assigned to agent1")
	require.NotContains(t, out, "no-op")

	// Verify the issue is assigned in the database
	iss := mustGetIssueViaHTTP(t, env.URL, pid, issue.ShortID)
	require.NotNil(t, iss.Owner)
	assert.Equal(t, "agent1", *iss.Owner)
}

func TestClaim_TTLValidation(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
	}{
		{value: "59s", want: "between 1m and 24h"},
		{value: "24h1s", want: "between 1m and 24h"},
		{value: "90.5s", want: "whole number of seconds"},
		{value: "120", want: "missing unit"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(),
				"claim", "abcd", "--ttl", tc.value)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestClaim_ForceAndIfUnownedAreMutuallyExclusive(t *testing.T) {
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(),
		"claim", "abcd", "--force", "--if-unowned")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "if-unowned")
	assert.Contains(t, err.Error(), "force")
}

func TestPrintClaimMutationIncludesAssignmentExpiry(t *testing.T) {
	const response = `{"issue":{"short_id":"abcd","owner":"agent1","assignment_expires_on":"2026-09-17T21:30:00Z"},"changed":true}`

	t.Run("human", func(t *testing.T) {
		clitest.ResetFlags(t)
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
		assert.Equal(t, "abcd assigned to agent1 until 2026-09-17T21:30:00Z\n", out.String())
	})

	t.Run("agent", func(t *testing.T) {
		clitest.ResetFlags(t)
		cli.Flags.Mode = cli.OutputAgent
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)

		require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
		assert.Contains(t, out.String(), "Owner: agent1\n")
		assert.Contains(t, out.String(), "Assignment-Expires-On: 2026-09-17T21:30:00Z\n")
	})
}

func TestPrintClaimMutationTimedNoOpIncludesAssignmentExpiry(t *testing.T) {
	clitest.ResetFlags(t)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	const response = `{"issue":{"short_id":"abcd","owner":"agent1","assignment_expires_on":"2026-09-17T21:30:00Z"},"changed":false}`

	require.NoError(t, printClaimMutation(cmd, []byte(response), ""))
	assert.Equal(t, "abcd already assigned to agent1 until 2026-09-17T21:30:00Z (no-op)\n", out.String())
}

var claimPath = fakeIssuePath("abc4", "/actions/claim")

func TestClaimSendsItsOptions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want api.ClaimRequestBody
	}{
		{nil, api.ClaimRequestBody{}},
		{[]string{"--ttl", "2m"}, api.ClaimRequestBody{TTLSeconds: new(int64(120))}},
		{[]string{"--if-unowned", "--ttl", "2h"}, api.ClaimRequestBody{IfUnowned: true, TTLSeconds: new(int64(7200))}},
		{[]string{"--force"}, api.ClaimRequestBody{Force: true}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
			d.Output(append([]string{"--as", "worker", "claim", "abc4"}, tc.args...)...)
			var got api.ClaimRequestBody
			d.Request(http.MethodPost, claimPath).Decode(t, &got)
			tc.want.Actor = "worker"
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaimOutput(t *testing.T) {
	expires := time.Date(2026, 9, 17, 21, 30, 0, 0, time.UTC)
	owned := func(i *api.IssueOut) { i.Owner = new("worker") }
	timed := func(i *api.IssueOut) { i.AssignmentExpiresOn = &expires }
	for _, tc := range []struct {
		name         string
		response     api.ClaimResponseBody
		human, agent string
	}{
		{
			"claimed", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue, Changed: true},
			"abc4 assigned to worker\n",
			"OK claim abc4\nIssue: abc4 \"plain work\"\nStatus: open\nOwner: worker\n",
		},
		{
			"timed", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned, timed).Issue, Changed: true},
			"abc4 assigned to worker until 2026-09-17T21:30:00Z\n",
			"OK claim abc4\nIssue: abc4 \"plain work\"\nStatus: open\nOwner: worker\nAssignment-Expires-On: 2026-09-17T21:30:00Z\n",
		},
		{
			"already owned", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue},
			"abc4 already assigned to worker (no-op)\n",
			"OK claim abc4 changed=false\nIssue: abc4 \"plain work\"\nStatus: open\nOwner: worker\n",
		},
		{
			"taken over", api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work", owned).Issue, Changed: true, PreviousOwner: new("former-worker")},
			"abc4 assigned to worker (was: former-worker)\n",
			"OK claim abc4\nIssue: abc4 \"plain work\"\nStatus: open\nOwner: worker\nPrevious-Owner: former-worker\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+claimPath, api.ClaimResponse{Body: tc.response})
			assert.Equal(t, tc.human, d.Output("claim", "abc4"))
			assert.Equal(t, tc.agent, d.Output("--agent", "claim", "abc4"))
			assert.Empty(t, d.Output("--quiet", "claim", "abc4"))
		})
	}
}

// A refused claim must not leave its follow-up comment. The fake daemon fails
// the test if one is sent.
func TestClaimReportsARefusal(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		kind         cli.ErrKind
		refusal      api.ErrorEnvelope
	}{
		{http.StatusConflict, cli.ExitConflict, cli.KindConflict, fakeErrorHint("already_claimed", "issue is already assigned to other-worker", "choose another issue")},
		{http.StatusServiceUnavailable, cli.ExitDaemonUnavail, cli.KindFederationOffline, fakeErrorHint("federation_offline", "failed to push pending events for project spoke-project; claim was not sent", "retry once federation sync catches up")},
	} {
		t.Run(tc.refusal.Error.Code, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.RespondStatus("POST "+claimPath, tc.status, tc.refusal)
			stdout, _, err := d.Run("claim", "abc4", "--if-unowned", "--comment", "starting")
			got := clitest.RequireCLIError(t, err, tc.exit)
			assert.Equal(t, tc.refusal.Error, api.ErrorBody{Code: got.Code, Message: got.Message, Hint: got.Hint})
			assert.Equal(t, tc.kind, got.Kind)
			assert.Empty(t, stdout)
		})
	}
}

func TestClaimPostsItsCommentAfterTheClaim(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
	comments := fakeIssuePath("abc4", "/comments")
	respondComment(t, d, comments, claimPath)
	d.Output("claim", "abc4", "--comment", "Working on this now")
	assert.Equal(t, []string{"Working on this now"}, commentBodies(t, d, comments))
}

// On a spoke, the daemon forwards a timed claim to the hub inside the time that
// the command allows. That must leave one full remote dial plus time to finish.
func TestClaimSendsBudgetThatOutlivesHubForward(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+claimPath, api.ClaimResponse{Body: api.ClaimResponseBody{Issue: fakeIssue("abc4", "plain work").Issue, Changed: true}})
	d.Output("claim", "abc4", "--ttl", "1h")
	budget, err := strconv.Atoi(d.Request(http.MethodPost, claimPath).Header.Get(api.RequestTimeoutHeader))
	require.NoError(t, err)
	assert.Greater(t, budget, 12_000)
	assert.LessOrEqual(t, budget, 15_000)
}

// mustGetIssueViaHTTP retrieves an issue from the API and fails the test if it doesn't exist.
func mustGetIssueViaHTTP(t *testing.T, baseURL string, pid int64, ref string) struct {
	Owner *string `json:"owner"`
} {
	t.Helper()
	type response struct {
		Issue struct {
			Owner *string `json:"owner"`
		} `json:"issue"`
	}
	resp := clitest.GetJSON[response](t, baseURL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues/"+ref)
	return resp.Issue
}
