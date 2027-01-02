package commands

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
)

func TestMetaGetWorkspaceOverride(t *testing.T) {
	env, _, _ := realdaemon.SetupCLIWorkspace(t)
	beta, _ := realdaemon.InitLocalBoundWorkspace(t, env, "beta")
	alpha, pid := realdaemon.InitLocalBoundWorkspace(t, env, "alpha")
	ref := realdaemon.CreateIssue(t, env, pid, "metadata")
	t.Chdir(beta)
	out := realdaemon.RunCLI(t, env, alpha, "meta", "get", ref, "--agent")
	assert.Contains(t, out, "OK meta get alpha#"+ref+" ")
}

func TestMetaGetProjectOverride(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	_, pid := realdaemon.InitLocalBoundWorkspace(t, env, "alpha")
	ref := realdaemon.CreateIssue(t, env, pid, "metadata")
	out := realdaemon.RunCLI(t, env, dir, "--project", "alpha", "meta", "get", ref, "--agent")
	assert.Contains(t, out, "OK meta get alpha#"+ref+" ")

	issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	clitest.ResetFlags(t)
	fullID := strings.ToLower(issue.UID)
	out = realdaemon.RunCLI(t, env, dir, "--project", "alpha", "meta", "get", fullID, "--agent")
	assert.Contains(t, out, "OK meta get "+fullID+" ")
}
