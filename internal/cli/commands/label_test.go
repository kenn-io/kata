package commands

import (
	"strings"
	"testing"

	"go.kenn.io/kata/internal/db"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestLabelAdd_HappyPath(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	out := clitest.RunCLI(t, env, dir, "label", "add", ref, "needs-review")
	assert.Contains(t, out, "needs-review")
}

func TestLabelAdd_AgentOutput(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	out := clitest.RunCLI(t, env, dir, "--agent", "label", "add", ref, "needs-review")

	assert.Regexp(t, `(?m)^OK label \S+ changed=true`, out)
	assert.Contains(t, out, "Label: needs-review")
	assert.Contains(t, out, "Action: added")
}

func TestLabelRm_HappyPath(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	clitest.RunCLI(t, env, dir, "label", "add", ref, "bug")
	out := clitest.RunCLI(t, env, dir, "label", "rm", ref, "bug")
	assert.True(t, strings.Contains(out, "removed") || strings.Contains(out, "unlabeled"))
}

func TestLabelRm_AgentOutput(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")
	clitest.RunCLI(t, env, dir, "label", "add", ref, "bug")

	clitest.ResetFlags(t)
	out := clitest.RunCLI(t, env, dir, "--agent", "label", "rm", ref, "bug")

	assert.Regexp(t, `(?m)^OK label \S+ changed=true`, out)
	assert.Contains(t, out, "Label: bug")
	assert.Contains(t, out, "Action: removed")
}

func TestLabelsList_PrintsCounts(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	clitest.RunCLI(t, env, dir, "label", "add", ref, "bug")
	out := clitest.RunCLI(t, env, dir, "labels")
	assert.Contains(t, out, "bug")
	assert.Contains(t, out, "1")
}

func TestLabelsList_AgentOutputIncludesCount(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	clitest.RunCLI(t, env, dir, "label", "add", ref, "bug")
	clitest.RunCLI(t, env, dir, "label", "add", ref, "safari")
	out := clitest.RunCLI(t, env, dir, "--agent", "labels")

	assert.Contains(t, out, "OK labels count=2\n")
	assert.Contains(t, out, "- label=bug count=1\n")
	assert.Contains(t, out, "- label=safari count=1")
}

// TestLabel_RejectsEmptyLabel covers hammer-test finding #8: label rm with an
// empty value used to URL-encode to "" and hit /labels/?actor=... which the
// daemon answered with a raw 404 page. Now both add and rm reject
// client-side with a uniform validation message.
func TestLabel_RejectsEmptyLabel(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "a")
	for _, args := range [][]string{
		{"label", "add", ref, ""},
		{"label", "rm", ref, "  "},
	} {
		clitest.ResetFlags(t)
		_, err := clitest.RunCLICapture(t, env, dir, args...)
		require.Errorf(t, err, "args %v should reject", args)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, ce.Message, "label must not be empty")
	}
}

func TestLabelAdd_WithComment_AppendsComment(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "a")

	clitest.RunCLI(t, env, dir, "label", "add", ref, "flaky", "--comment", "intermittent in CI")

	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, got.Comments, 1)
	assert.Equal(t, "intermittent in CI", got.Comments[0].Body)
}

func TestLabelRm_WithComment_AppendsComment(t *testing.T) {
	env, dir, pid, ref := clitest.SetupWorkspaceWithIssue(t, "a")
	clitest.RunCLI(t, env, dir, "label", "add", ref, "flaky")

	clitest.RunCLI(t, env, dir, "label", "rm", ref, "flaky", "--comment", "stable since 4.6")

	got := clitest.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, got.Comments, 1)
	assert.Equal(t, "stable since 4.6", got.Comments[0].Body)
}

// TestCreate_RejectsWhitespaceLabel covers the create --label case from
// hammer #8. Pflag's StringSliceVar drops a literal empty argument (""),
// but a whitespace-only label like "   " makes it through and used to be
// silently dropped by the daemon. Reject client-side instead.
func TestCreate_RejectsWhitespaceLabel(t *testing.T) {
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "create", "title", "--label", "   ")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "label must not be empty")
}

func TestLabelFilters(t *testing.T) {
	env, dir, pid, held := clitest.SetupWorkspaceWithIssue(t, "candidate held")
	free := clitest.CreateIssue(t, env, pid, "candidate free")
	clitest.RunCLI(t, env, dir, "label", "add", held, "hold")
	for _, command := range []string{"list", "ready", "next", "search"} {
		t.Run(command, func(t *testing.T) {
			args := []string{command}
			if command == "search" {
				args = append(args, "candidate")
			}
			out := clitest.RunCLI(t, env, dir, append(args, "--label", `"hold"`)...)
			assert.Contains(t, out, held)
			assert.NotContains(t, out, free)
			out = clitest.RunCLI(t, env, dir, append(args, "--label", "", "--label", " HOLD ")...)
			assert.Contains(t, out, held)
			assert.NotContains(t, out, free)
			out = clitest.RunCLI(t, env, dir, append(args, "--no-label", "parked, hold")...)
			assert.Contains(t, out, free)
			assert.NotContains(t, out, held)
			for _, value := range []string{"bug, on hold", "bug, ", "\u212A", "hold,"} {
				t.Run(value, func(t *testing.T) {
					for _, flag := range []string{"--label", "--no-label"} {
						_, err := clitest.RunCLICapture(t, env, dir, append(args, flag, value, "--json")...)
						got := clitest.RequireCLIError(t, err, cli.ExitValidation)
						assert.Equal(t, db.InvalidLabelMessage, got.Message)
						assert.Equal(t, "validation", got.Code)
					}
				})
			}
		})
	}
}
