package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestIssueMissNamesProject(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	id := realdaemon.CreateIssue(t, env, pid, "Pack crates")
	for _, args := range [][]string{
		{"show", "y2ta", "--json"},
		{"edit", id, "--blocks", "y2ta"},
		{"edit", id, "--parent", "y2ta"},
		{"create", "Ship crates", "--parent", "y2ta"},
		{"create", "Ship crates", "--blocks", "y2ta"},
		{"meta", "set", "y2ta", "x.check", "done", "--agent"},
		{"meta", "get", "y2ta", "x.check"},
		{"claim", "y2ta", "--if-unowned", "--ttl", "2h"},
	} {
		_, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), append([]string{"--workspace", dir}, args...)...)
		assert.Equal(t, "issue_not_found", clitest.RequireCLIError(t, err, cli.ExitNotFound).Code)
		assert.Contains(t, stderr, "issue y2ta not found in project kata")
		assert.Contains(t, stderr, "project#id")
	}
	for _, args := range [][]string{{"show", "kata#y2ta"}, {"edit", id, "--blocks=kata#y2ta"}} {
		_, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), append([]string{"--workspace", dir}, args...)...)
		assert.Equal(t, "issue_not_found", clitest.RequireCLIError(t, err, cli.ExitNotFound).Code)
		assert.Contains(t, stderr, "not found in project kata")
		assert.Contains(t, stderr, "project#id")
	}
}
