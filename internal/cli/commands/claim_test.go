package commands

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestClaim_HelpOmitsWorkAttention(t *testing.T) {
	help := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "claim", "--help"))
	assert.NotContains(t, help, "work.attention")
}

func TestClaim_Success(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)

	// Create an unowned issue
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim")

	// Claim it as agent1
	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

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
	env, dir := clitest.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "timed claim")

	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID, "--ttl", "2m")

	assert.Contains(t, out, "assigned to agent1 until ")
	stored := mustGetTimedIssueViaHTTP(t, env.URL, pid, issue.ShortID)
	require.NotNil(t, stored.AssignmentExpiresOn)
	remaining := time.Until(*stored.AssignmentExpiresOn)
	assert.Greater(t, remaining, 115*time.Second)
	assert.LessOrEqual(t, remaining, 2*time.Minute)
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

func TestClaim_AlreadyAssignedBySameActor(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)

	// Create and claim an issue as agent1
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim")
	clitest.ResetFlags(t)
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	// Claim it again as agent1
	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	// Should show no-op
	require.Contains(t, out, issue.ShortID)
	require.Contains(t, out, "already assigned to agent1")
	require.Contains(t, out, "no-op")

	// Verify the issue is still claimed in the database
	iss := mustGetIssueViaHTTP(t, env.URL, pid, issue.ShortID)
	require.NotNil(t, iss.Owner)
	assert.Equal(t, "agent1", *iss.Owner)
}

func TestClaim_IfUnownedRejectsSameActor(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "guarded claim")
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	_, err := clitest.RunCLICapture(t, env, dir, "--as", "agent1", "claim", issue.ShortID, "--if-unowned")

	cliErr := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Contains(t, strings.ToLower(cliErr.Message), "already assigned")
	assert.NotContains(t, cliErr.Message, "--force")
}

func TestClaim_ForceAndIfUnownedAreMutuallyExclusive(t *testing.T) {
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(),
		"claim", "abcd", "--force", "--if-unowned")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "if-unowned")
	assert.Contains(t, err.Error(), "force")
}

func TestClaim_Conflict(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)

	// Create and claim an issue as agent1
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim conflict")
	clitest.ResetFlags(t)
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	// Try to claim it as agent2 without force
	clitest.ResetFlags(t)
	_, err := clitest.RunCLICapture(t, env, dir, "--as", "agent2", "claim", issue.ShortID)

	// Should return conflict error
	require.Error(t, err)
	ce := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Contains(t, strings.ToLower(ce.Message), "already assigned")
}

func TestClaim_ForceOverride(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)

	// Create and claim an issue as agent1
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim force")
	clitest.ResetFlags(t)
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	// Claim it as agent2 with force
	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent2", "claim", "--force", issue.ShortID)

	// Should succeed
	require.Contains(t, out, issue.ShortID)
	require.Contains(t, out, "assigned to agent2")

	// Verify the issue is now assigned to agent2
	iss := mustGetIssueViaHTTP(t, env.URL, pid, issue.ShortID)
	require.NotNil(t, iss.Owner)
	assert.Equal(t, "agent2", *iss.Owner)
}

func TestClaim_ForceOverrideShowsPreviousOwner(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)

	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim force previous")
	clitest.ResetFlags(t)
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent2", "claim", "--force", issue.ShortID)

	require.Contains(t, out, "assigned to agent2")
	require.Contains(t, out, "was: agent1")
}

func TestClaim_AgentOutputIncludesOwner(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim agent")

	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent1", "--agent", "claim", issue.ShortID)

	assert.Regexp(t, `(?m)^OK claim \S+`, out)
	assert.Contains(t, out, "Owner: agent1")
}

func TestClaim_AgentForceOutputIncludesPreviousOwner(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim agent previous")
	clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID)

	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent2", "--agent", "claim", "--force", issue.ShortID)

	assert.Regexp(t, `(?m)^OK claim \S+`, out)
	assert.Contains(t, out, "Owner: agent2")
	assert.Contains(t, out, "Previous-Owner: agent1")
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

func TestClaim_WithComment(t *testing.T) {
	env, dir := clitest.SetupCLIEnv(t)

	// Create an unowned issue
	issue := clitest.CreateIssueViaHTTPFull(t, env, dir, "test claim with comment")

	// Claim it with a comment
	clitest.ResetFlags(t)
	out := clitest.RunCLIAs(t, env, dir, "agent1", "claim", issue.ShortID, "--comment", "Working on this now")

	// Should succeed
	require.Contains(t, out, issue.ShortID)
	require.Contains(t, out, "assigned to agent1")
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

func mustGetTimedIssueViaHTTP(t *testing.T, baseURL string, pid int64, ref string) struct {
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
