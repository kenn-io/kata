package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestClosedReasonAndSuccessorReachShowSearchAndList(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	old := realdaemon.CreateIssue(t, env, pid, "zebrafish ledger")
	replacement := realdaemon.CreateIssue(t, env, pid, "replacement plan")
	realdaemon.RunCLI(t, env, dir, "close", old, "--superseded-by", replacement,
		"--message", "Replaced by the newer plan, nothing left here.")

	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", old), "[closed · superseded by kata#"+replacement+"]")
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", old, "--agent"), "Successor: kata#"+replacement)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "search", "zebrafish"), "closed · superseded by "+replacement+"  ")
	list := realdaemon.RunCLI(t, env, dir, "list", "--status", "closed")
	assert.Contains(t, list, "· superseded by "+replacement)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "list", "--status", "closed", "--agent"), "successor="+replacement)
}
