package endtoend

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestDeadlineSetsTimedDeadlineAndClearsIt(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "timed deadline issue")

	out := realdaemon.RunCLI(t, env, dir, "deadline", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "deadline_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = realdaemon.RunCLI(t, env, dir, "deadline", ref, "-")
	assert.Contains(t, out, "deadline_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestScheduleSetsTimedGateAndClearsIt(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "timed schedule issue")

	out := realdaemon.RunCLI(t, env, dir, "schedule", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "scheduled_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = realdaemon.RunCLI(t, env, dir, "schedule", ref, "-")
	assert.Contains(t, out, "scheduled_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestScheduleClosedSomedayIssue(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Cancelled task")
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "someday", "true", "--json-value")
	realdaemon.RunCLI(t, env, dir, "close", ref, "--wontfix", "--message", "The project was cancelled, so we no longer need to schedule this task.")
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "schedule", ref, "2099-05-05"), "Someday")
}

func TestScheduleSomedayHint(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	_, pid := realdaemon.InitLocalBoundWorkspace(t, env, "other")
	for _, mode := range []string{"human", "agent", "json"} {
		ref := realdaemon.CreateIssue(t, env, pid, "Parked task "+mode)
		target := "other#" + ref
		assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "schedule", target, "2099-05-04"), "Someday")
		realdaemon.RunCLI(t, env, dir, "meta", "set", target, "someday", "true", "--json-value")
		args := []string{"--format", mode, "schedule", target, "2099-05-05"}
		assertSomedayHint(t, realdaemon.RunCLI(t, env, dir, args...), target)
		assertSomedayHint(t, realdaemon.RunCLI(t, env, dir, append(args, "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")...), target)
		issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
		require.Equal(t, "true", notificationMetadata(t, issue.Issue.Metadata)["someday"])
		assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "schedule", target, "--repeat", "-"), "Someday")
	}
}

func assertSomedayHint(t *testing.T, out, target string) []string {
	t.Helper()
	var command string
	if json.Valid([]byte(out)) {
		var result struct {
			Hints []cli.Hint `json:"hints"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		require.Len(t, result.Hints, 1)
		hint := result.Hints[0]
		assert.Equal(t, "someday", hint.Code)
		command = hint.Next
		require.NotEmpty(t, command)
		out = hint.Message
		assert.Contains(t, out, command)
	} else {
		_, rest, found := strings.Cut(out, "To remove the hold, run ")
		require.True(t, found)
		command, _, _ = strings.Cut(rest, "\n")
	}
	assert.Contains(t, out, "ready")
	args := clitest.RetryShellArgs(t, command)
	require.GreaterOrEqual(t, len(args), 5)
	assert.Equal(t, []string{"meta", "unset"}, args[:2])
	assert.Contains(t, args, "--workspace")
	assert.Equal(t, []string{"--", target, "someday"}, args[len(args)-3:])
	return args
}

func TestNotifyFollowUpSomedayHint(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Await an answer")
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "someday", "true", "--json-value")
	for _, mode := range []string{"human", "agent", "json"} {
		out := realdaemon.RunCLIAs(t, env, dir, "coordinator", "--format", mode, "notify", ref, "--to", "alex-outside", "--message", "Please decide", "--follow-up", "2025-05-05")
		next := assertSomedayHint(t, out, ref)
		if mode == "json" {
			assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "ready"), ref)
			realdaemon.RunCLI(t, env, dir, next...)
			assert.Contains(t, realdaemon.RunCLI(t, env, dir, "ready"), ref)
		}
	}
}
