package commands

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestTeammateInvalidDefaultAllowsNonIssueCommands(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	_, err := realdaemon.RunCLICapture(t, env, dir, "projects", "rename", clitest.Itoa(pid), "renamed-project")
	require.NoError(t, err)
	_, err = realdaemon.RunCLICapture(t, env, dir, "tokens", "create", "--actor", "worker", "--expires-in", "1h")
	require.NoError(t, err)
}

func TestTeammateInvalidDefaultAllowsReadsAndRejectsMutations(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "Existing issue")
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	realdaemon.RunCLI(t, env, dir, "show", ref)
	_, err := realdaemon.RunCLICapture(t, env, dir, "edit", ref, "--title", "Updated")
	require.ErrorContains(t, err, "teammate")
	_, err = realdaemon.RunCLICapture(t, env, dir, "edit", ref, "--title", "Updated", "--teammate=bad/handle")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	require.Equal(t, cli.KindValidation, ce.Kind)
	require.Contains(t, ce.Message, "teammate")
	before := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Equal(t, "Existing issue", before.Issue.Title)
	realdaemon.RunCLI(t, env, dir, "--teammate=", "edit", ref, "--title", "Updated")
	realdaemon.RunCLI(t, env, dir, "--teammate=", "comment", ref, "--body", "No attribution")
	got := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Equal(t, "Updated", got.Issue.Title)
	require.Len(t, got.Comments, 1)
	require.Empty(t, got.Comments[0].Teammate)
	_, err = realdaemon.RunCLICapture(t, env, dir, "mcp", "serve")
	require.ErrorContains(t, err, "teammate")
}
