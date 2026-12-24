package endtoend

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestLabelAdd_HappyPath(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "a")

	out := realdaemon.RunCLI(t, env, dir, "label", "add", ref, "needs-review")
	assert.Contains(t, out, "needs-review")
}

func TestLabelRm_HappyPath(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "a")

	realdaemon.RunCLI(t, env, dir, "label", "add", ref, "bug")
	out := realdaemon.RunCLI(t, env, dir, "label", "rm", ref, "bug")
	assert.True(t, strings.Contains(out, "removed") || strings.Contains(out, "unlabeled"))
}

func TestLabelsList_PrintsCounts(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "a")

	realdaemon.RunCLI(t, env, dir, "label", "add", ref, "bug")
	out := realdaemon.RunCLI(t, env, dir, "labels")
	assert.Contains(t, out, "bug")
	assert.Contains(t, out, "1")
}
