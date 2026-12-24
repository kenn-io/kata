package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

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
