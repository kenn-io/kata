package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestAssign_RoundTrip(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "x")

	assert.Equal(t, ref+" assigned to alice", realdaemon.RunCLI(t, env, dir, "assign", ref, "alice"))
	assert.Equal(t, ref+" unassigned", realdaemon.RunCLI(t, env, dir, "unassign", ref))
	assert.Equal(t, ref+" already unassigned (no-op)", realdaemon.RunCLI(t, env, dir, "unassign", ref))
}
