package endtoend

import (
	"encoding/json/v2"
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
