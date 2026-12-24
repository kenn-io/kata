package issuecmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestAssign_RoundTrip(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "x")

	out := clitest.RunCLI(t, env, dir, "assign", ref, "alice")
	assert.True(t, strings.Contains(out, "assigned") ||
		strings.Contains(out, "alice"))

	uOut := clitest.RunCLI(t, env, dir, "unassign", ref)
	assert.True(t, strings.Contains(uOut, "unassigned"))
}

func TestAssign_AgentOutput(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "x")

	out := clitest.RunCLI(t, env, dir, "--agent", "assign", ref, "wesm")

	assert.Regexp(t, `(?m)^OK assign \S+ changed=true`, out)
	assert.Contains(t, out, "Owner: wesm")
}

func TestUnassign_AgentOutput(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "x")
	clitest.RunCLI(t, env, dir, "assign", ref, "wesm")

	clitest.ResetFlags(t)
	out := clitest.RunCLI(t, env, dir, "--agent", "unassign", ref)

	assert.Regexp(t, `(?m)^OK unassign \S+ changed=true`, out)
	assert.Contains(t, out, "Owner-Cleared: true")
}

func TestAssign_WithComment_AppendsComment(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "x")

	clitest.RunCLI(t, env, dir, "assign", ref, "alice", "--comment", "owns the auth area")

	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, got.Comments, 1)
	assert.Equal(t, "owns the auth area", got.Comments[0].Body)
}

func TestUnassign_WithComment_AppendsComment(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "x")
	clitest.RunCLI(t, env, dir, "assign", ref, "alice")

	clitest.RunCLI(t, env, dir, "unassign", ref, "--comment", "rolling off")

	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, got.Comments, 1)
	assert.Equal(t, "rolling off", got.Comments[0].Body)
}

func TestUnassign_ExpectOwnerMatches(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "x")
	clitest.RunCLI(t, env, dir, "assign", ref, "agent-a")

	out := clitest.RunCLI(t, env, dir, "unassign", ref, "--expect-owner", "agent-a")

	assert.Contains(t, out, "unassigned")
}

func TestUnassign_ExpectOwnerMismatchDoesNotAppendComment(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "x")
	clitest.RunCLI(t, env, dir, "assign", ref, "agent-b")

	_, err := clitest.RunCLICapture(t, env, dir, "unassign", ref,
		"--expect-owner", "agent-a", "--comment", "release if unchanged")

	cliErr := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "owner_mismatch", cliErr.Code)
	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	assert.Empty(t, got.Comments)
}

func TestUnassign_BlankExpectOwnerIsValidationError(t *testing.T) {
	for _, expected := range []string{"", "   "} {
		t.Run("value="+expected, func(t *testing.T) {
			env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "x")

			_, err := clitest.RunCLICapture(t, env, dir, "unassign", ref, "--expect-owner", expected)

			cliErr := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Contains(t, cliErr.Message, "--expect-owner")
		})
	}
}
