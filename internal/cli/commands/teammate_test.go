package commands

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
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

func TestTeammateInferenceScope(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "00000000-0000-4000-8000-000000000001")
	for _, tc := range []struct {
		command, want string
	}{
		{"mcp serve", ""}, {"tui", ""},
		{"agent-hook contract", ""}, {"agent-contract-hook", ""},
		{"attention-hook", ""}, {"comment edit", "codex"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			cmd, rest, err := NewRootCmd().Find(strings.Fields(tc.command))
			require.NoError(t, err)
			require.Empty(t, rest)
			cmd.SetContext(t.Context())
			_, err = cli.ResolveTeammate(cmd)
			require.NoError(t, err)
			request, ok := selection.FromRequest(cmd.Context())
			require.True(t, ok)
			require.Equal(t, tc.want, request)
		})
	}
}

func TestNextClaimRecordsTeammateAndRejectsInvalid(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "Ready task")

	_, err := realdaemon.RunCLICapture(t, env, dir, "--teammate=bad/handle", "next", "--claim", "--ttl", "1h")
	require.ErrorContains(t, err, "teammate")
	unchanged := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Nil(t, unchanged.Issue.Owner)

	realdaemon.RunCLI(t, env, dir, "--teammate=worker-1", "next", "--claim", "--ttl", "1h")
	got := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		IssueUID: got.Issue.UID, Types: []string{"issue.assigned"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Contains(t, events[0].Payload, `"attributed_teammate":"worker-1"`)
}
