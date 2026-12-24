package endtoend

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
