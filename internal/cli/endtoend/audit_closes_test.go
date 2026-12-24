package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

// wontfixMessage is the canned ≥60-char wontfix message used by the
// audit tests. Centralizing it keeps the per-test lines under 100
// chars (which the close prose alone otherwise blows past).
const wontfixMessage = "Decided not to fix; out of scope for this milestone and product direction."

// TestAuditCloses_ListsAllClosesInWindow verifies the happy path: every
// close event in the default (open) window surfaces in the JSON output
// with its reason intact.
func TestAuditCloses_ListsAllClosesInWindow(t *testing.T) {
	env, dir, pid, refOne := realdaemon.SetupWorkspaceWithIssue(t, "issue one")
	refTwo := realdaemon.CreateIssue(t, env, pid, "issue two")
	realdaemon.RunCLI(t, env, dir, "close", refOne, "--done",
		"--message", "Fixed first issue and ran the auth tests.",
		"--commit", "abc1234")
	realdaemon.RunCLI(t, env, dir, "close", refTwo, "--wontfix",
		"--message", wontfixMessage)

	out := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--json")
	assert.Contains(t, out, `"issue":"`+refOne+`"`)
	assert.Contains(t, out, `"issue":"`+refTwo+`"`)
	assert.Contains(t, out, `"reason":"done"`)
	assert.Contains(t, out, `"reason":"wontfix"`)
}
