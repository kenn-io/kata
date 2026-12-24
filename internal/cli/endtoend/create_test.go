package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestCreate_AgentOutput(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "create", "first issue")

	assert.Regexp(t, `(?m)^OK create \S+`, out)
	assert.Contains(t, out, `Issue: `)
	assert.Contains(t, out, `Status: open`)
}
