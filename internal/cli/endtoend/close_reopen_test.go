package endtoend

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestCloseReopen_RoundTrip(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "test issue")

	out := realdaemon.RunCLI(t, env, dir, "close", ref,
		"--reason", "wontfix",
		"--message", "Decided not to fix this; it doesn't match the current product direction.")
	assert.Contains(t, out, "closed")
	assert.Contains(t, out, "Reminder:")

	out = realdaemon.RunCLI(t, env, dir, "reopen", ref)
	assert.Contains(t, out, "open")
	assert.NotContains(t, out, "Reminder:")
}

func TestClose_AgentReviewBlockedParent(t *testing.T) {
	env, dir, pid, parent := realdaemon.SetupWorkspaceWithIssue(t, "Release bundle")
	child := realdaemon.CreateIssue(t, env, pid, "Check packaging")
	blocker := realdaemon.CreateIssue(t, env, pid, "Obtain approval")
	realdaemon.RunCLI(t, env, dir, "edit", child, "--parent", parent)
	realdaemon.RunCLI(t, env, dir, "edit", parent, "--blocked-by", blocker)

	stdout, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "close", child, "--done", "--agent",
		"--message", "Completed the sample work and checked the result against the fixture.",
		"--test", "test -d .")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Status: closed")
	assert.Contains(t, stderr, "Hint: parent kata#"+parent+" has no open children and is still blocked by kata#"+blocker+". Review it with kata show")
}

func TestClose_ReviewCrossProjectParent(t *testing.T) {
	env, dir, pid, child := realdaemon.SetupWorkspaceWithIssue(t, "Check packaging")
	_, other := realdaemon.InitLocalBoundWorkspace(t, env, "other")
	parent := "other#" + realdaemon.CreateIssue(t, env, other, "Release bundle")
	blocker := realdaemon.CreateIssue(t, env, pid, "Obtain approval")
	closed := realdaemon.CreateIssue(t, env, pid, "Verify labels")
	deleted := realdaemon.CreateIssue(t, env, pid, "Obsolete check")
	outgoing := realdaemon.CreateIssue(t, env, pid, "Publish release")
	realdaemon.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)
	for _, ref := range []string{blocker, closed, deleted} {
		realdaemon.CreateLinkViaHTTP(t, env, pid, ref, "blocks", parent)
	}
	realdaemon.RunCLI(t, env, dir, "edit", parent, "--blocks", "kata#"+outgoing)
	realdaemon.RunCLI(t, env, dir, "delete", deleted, "--force", "--confirm", "DELETE kata#"+deleted)
	realdaemon.RunCLI(t, env, dir, "close", closed, "--done", "--test", "true",
		"-m", "Checked the labels against the release checklist.")

	stdout, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, "close", child, "--wontfix", "--json", "--quiet",
		"-m", "The packaging check is redundant because the release job already covers it.")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var result struct {
		Hints []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &result))
	require.Len(t, result.Hints, 1)
	hint := result.Hints[0]
	assert.Equal(t, "parent_ready", hint.Code)
	assert.Contains(t, hint.Message, "parent "+parent+" has no open children and is still blocked by kata#"+blocker+". Review it with kata show")
}

func TestCloseDependentUnblocked(t *testing.T) {
	env, dir, pid, old := realdaemon.SetupWorkspaceWithIssue(t, "Compile data")
	next := realdaemon.CreateIssue(t, env, pid, "Revised data")
	dep := realdaemon.CreateIssue(t, env, pid, "Send release")
	parent := realdaemon.CreateIssue(t, env, pid, "Prepare assets")
	realdaemon.RunCLI(t, env, dir, "edit", old, "--parent", parent, "--blocks", dep)
	message := "this close unblocks kata#" + dep + "; kata#" + next + " doesn't block it"
	args := []string{"close", old, "--duplicate-of", next, "--message", "Track the corrected import instead."}
	_, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, append(args, "--dry-run", "--agent")...)
	require.NoError(t, err, stderr)
	require.Contains(t, stderr, message)
	require.Equal(t, "open", realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, old).Issue.Status)

	out, stderr, err := realdaemon.RunCLIWithErr(t, env, dir, append(args, "--json")...)
	require.NoError(t, err, stderr)
	require.NotContains(t, stderr, "Hint:")
	var response struct{ Hints []cli.Hint }
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	require.Len(t, response.Hints, 2)
	require.Equal(t, "parent_ready", response.Hints[0].Code)
	require.Equal(t, "dependent_unblocked", response.Hints[1].Code)
	require.Equal(t, message, response.Hints[1].Message)
	require.Empty(t, response.Hints[1].Next)
	require.Contains(t, realdaemon.RunCLI(t, env, dir, "ready"), dep)
}
