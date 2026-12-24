package endtoend

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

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

func TestClaim_TTLAssignsUntilDaemonDeadline(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	for _, ttl := range []time.Duration{time.Minute, 2 * time.Minute, 24 * time.Hour} {
		t.Run(ttl.String(), func(t *testing.T) {
			issue := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "timed claim "+ttl.String())

			clitest.ResetFlags(t)
			before := time.Now()
			out := realdaemon.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID, "--ttl", ttl.String())
			after := time.Now()

			assert.Contains(t, out, "assigned to agent1 until ")
			stored := mustGetIssueViaHTTP(t, env.URL, pid, issue.ShortID)
			require.NotNil(t, stored.AssignmentExpiresOn)
			assert.WithinRange(t, *stored.AssignmentExpiresOn,
				before.Add(ttl).Truncate(time.Millisecond), after.Add(ttl))
		})
	}
}

func TestClaim_AgentGuardedConflict(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	issue := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "guarded timed claim")
	realdaemon.RunCLIAs(t, env, dir, "alice", "claim", issue.ShortID, "--ttl", "5m")
	stored := mustGetIssueViaHTTP(t, env.URL, pid, issue.ShortID)
	require.NotNil(t, stored.AssignmentExpiresOn)

	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	for _, tc := range []struct{ actor, hint string }{
		{"bob", "choose another issue or check kata status <ref>"},
		{"alice", "choose another issue; if this session made the claim, omit --if-unowned and pass --ttl to renew it"},
	} {
		t.Run(tc.actor, func(t *testing.T) {
			_, stderr, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", dir, "--agent",
				"--as", tc.actor, "claim", issue.ShortID, "--if-unowned", "--ttl", "5m")
			_ = clitest.RequireCLIError(t, err, cli.ExitConflict)
			assert.Contains(t, stderr, "already assigned to alice until "+stored.AssignmentExpiresOn.Format(time.RFC3339Nano))
			assert.Contains(t, stderr, "\nHint: "+tc.hint+"\n")
		})
	}
}

func TestClaim_AgentGuardedConflictPermanent(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	issue := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "permanent assignment")
	const owner = "alice"
	realdaemon.RunCLIAs(t, env, dir, "admin", "assign", issue.ShortID, owner)

	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)
	_, stderr, err := clitest.ExecuteRootCapture(t, ctx, "--workspace", dir, "--agent",
		"--as", owner, "claim", issue.ShortID, "--if-unowned", "--ttl", "5m")
	_ = clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Contains(t, stderr, "already assigned to alice\nHint: choose another issue or check kata status <ref>\n")
}

// mustGetIssueViaHTTP retrieves an issue from the API and fails the test if it doesn't exist.
func mustGetIssueViaHTTP(t *testing.T, baseURL string, pid int64, ref string) struct {
	Owner               *string    `json:"owner"`
	AssignmentExpiresOn *time.Time `json:"assignment_expires_on"`
} {
	t.Helper()
	type response struct {
		Issue struct {
			Owner               *string    `json:"owner"`
			AssignmentExpiresOn *time.Time `json:"assignment_expires_on"`
		} `json:"issue"`
	}
	resp := clitest.GetJSON[response](t, baseURL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues/"+ref)
	return resp.Issue
}
