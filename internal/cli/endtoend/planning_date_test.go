package endtoend

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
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

func assertSomedayHint(t *testing.T, out, target string) {
	t.Helper()
	if json.Valid([]byte(out)) {
		var result struct {
			Hints []cli.Hint `json:"hints"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &result))
		if !assert.Len(t, result.Hints, 1) {
			return
		}
		assert.Equal(t, "someday", result.Hints[0].Code)
		out = result.Hints[0].Message
	}
	assert.Contains(t, out, "ready")
	assert.Contains(t, out, "kata meta unset ")
	assert.Contains(t, out, "--workspace")
	if strings.Contains(target, "#") {
		target = "'" + target + "'"
	}
	assert.Contains(t, out, " -- "+target+" someday")
}

func TestScheduleSomedayMovedRef(t *testing.T) {
	env, dir, source, current, _ := setupMoveCLIProjects(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, UID: "01HZNQ7VFPK1XGD8R5MABXD4EX", Title: "moving task", Author: "worker"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: current.ID, UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Title: "collision", Author: "worker"})
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: current.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	moved, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.NotEqual(t, issue.ShortID, moved.ShortID)

	ref := source.Name + "#" + issue.ShortID
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "someday", "true", "--json-value")
	assertSomedayHint(t, realdaemon.RunCLI(t, env, dir, "schedule", ref, "2099-05-05"), ref)
}

func TestScheduleSomedayLeadingHyphen(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	_, pid := realdaemon.InitLocalBoundWorkspace(t, env, "-demo")
	ref := "-demo#" + realdaemon.CreateIssue(t, env, pid, "Parked task")
	realdaemon.RunCLI(t, env, dir, "meta", "set", "--json-value", "--", ref, "someday", "true")
	assertSomedayHint(t, realdaemon.RunCLI(t, env, dir, "schedule", "--", ref, "2099-05-05"), ref)
}

func TestNotifyFollowUpSomedayHint(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Await an answer")
	realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "someday", "true", "--json-value")
	for _, mode := range []string{"human", "agent", "json"} {
		out := realdaemon.RunCLIAs(t, env, dir, "coordinator", "--format", mode, "notify", ref, "--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10")
		assertSomedayHint(t, out, ref)
	}
}
