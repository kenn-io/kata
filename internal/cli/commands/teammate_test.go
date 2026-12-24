package commands

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestTeammateInvalidDefaultAllowsNonIssueCommands(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	_, err := clitest.RunCLICapture(t, env, dir, "projects", "rename", clitest.Itoa(pid), "renamed-project")
	require.NoError(t, err)
	_, err = clitest.RunCLICapture(t, env, dir, "tokens", "create", "--actor", "worker", "--expires-in", "1h")
	require.NoError(t, err)
}

func TestTeammateInvalidDefaultAllowsReadsAndRejectsMutations(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "Existing issue")
	t.Setenv("KATA_TEAMMATE", "bad/handle")
	clitest.RunCLI(t, env, dir, "show", ref)
	_, err := clitest.RunCLICapture(t, env, dir, "edit", ref, "--title", "Updated")
	require.ErrorContains(t, err, "teammate")
	_, err = clitest.RunCLICapture(t, env, dir, "edit", ref, "--title", "Updated", "--teammate=bad/handle")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	require.Equal(t, cli.KindValidation, ce.Kind)
	require.Contains(t, ce.Message, "teammate")
	before := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Equal(t, "Existing issue", before.Issue.Title)
	clitest.RunCLI(t, env, dir, "--teammate=", "edit", ref, "--title", "Updated")
	clitest.RunCLI(t, env, dir, "--teammate=", "comment", ref, "--body", "No attribution")
	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Equal(t, "Updated", got.Issue.Title)
	require.Len(t, got.Comments, 1)
	require.Empty(t, got.Comments[0].Teammate)
	_, err = clitest.RunCLICapture(t, env, dir, "mcp", "serve")
	require.ErrorContains(t, err, "teammate")
}
