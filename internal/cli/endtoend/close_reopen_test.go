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
