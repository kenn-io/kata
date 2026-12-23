package commands

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestRestore_ClearsDeletedAt(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "delete me")

	clitest.RunCLI(t, env, dir, "delete", short, "--force", "--confirm", "DELETE kata#"+short)
	output := clitest.RunCLI(t, env, dir, "restore", short)
	assert.Contains(t, output, "restored")
}

func TestRestore_AgentOutput(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "delete me")
	clitest.RunCLI(t, env, dir, "delete", short, "--force", "--confirm", "DELETE kata#"+short)

	clitest.ResetFlags(t)
	out := clitest.RunCLI(t, env, dir, "--agent", "restore", short)

	assert.Regexp(t, `(?m)^OK restore \S+ changed=true`, out)
	assert.Contains(t, out, "Deleted: false")
}
