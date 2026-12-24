package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestSearch_ReturnsMatchedIssues(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.CreateIssue(t, env, pid, "fix login crash on Safari")
	realdaemon.CreateIssue(t, env, pid, "unrelated issue")

	out := realdaemon.RunCLI(t, env, dir, "search", "login Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

// TestSearch_ModeFlagsMutuallyExclusive pins that --lexical/--hybrid/--semantic
// cannot be combined; each conflicting pair is a validation error.
func TestSearch_ModeFlagsMutuallyExclusive(t *testing.T) {
	pairs := [][]string{
		{"--lexical", "--hybrid"},
		{"--lexical", "--semantic"},
		{"--hybrid", "--semantic"},
	}
	for _, p := range pairs {
		args := append([]string{"search", "x"}, p...)
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

// TestSearch_RejectsNonPositiveLimit covers hammer-test #5: --limit
// 0/-1 used to be silently treated as "no limit" because
// the request only set the param when limit > 0. Now mirrors
// list/ready/events/daemon-logs validation.
func TestSearch_RejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "search", "x", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}
