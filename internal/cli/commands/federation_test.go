package commands

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestFederationStatusInvisibilityNonFederatedShowUnchanged(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "ordinary issue")

	out := realdaemon.RunCLI(t, env, dir, "show", short)

	assert.Contains(t, out, short+"  ordinary issue  [open]  by tester")
	clitest.AssertNoFederationInternals(t, out)
}
