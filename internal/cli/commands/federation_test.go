package commands

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestFederationStatusInvisibilityNonFederatedShowUnchanged(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "ordinary issue")

	out := clitest.RunCLI(t, env, dir, "show", short)

	assert.Contains(t, out, short+"  ordinary issue  [open]  by tester")
	clitest.AssertNoFederationInternals(t, out)
}
