package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestDeadlineSetsTimedDeadlineAndClearsIt(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "timed deadline issue")

	out := clitest.RunCLI(t, env, dir, "deadline", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "deadline_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = clitest.RunCLI(t, env, dir, "deadline", ref, "-")
	assert.Contains(t, out, "deadline_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestDeadlineAcceptsUTCInstantAndRejectsNumericOffset(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "deadline instant issue")

	clitest.RunCLI(t, env, dir, "deadline", ref, "2026-09-01T16:30:00Z")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01T16:30:00Z"}`, string(issue.Issue.Metadata))

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "deadline", ref, "2026-09-01T09:30:00-07:00")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "invalid_metadata_value")
}

func TestDeadlineHonorsIfMatch(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "conditional deadline issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "deadline", "--if-match", "rev-99", ref, "2026-09-01")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	clitest.RunCLI(t, env, dir, "deadline", "--if-match", "1", ref, "2026-09-01")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deadline_on":"2026-09-01"}`, string(issue.Issue.Metadata))
}

func TestScheduleSetsTimedGateAndClearsIt(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "timed schedule issue")

	out := clitest.RunCLI(t, env, dir, "schedule", ref, "2026-09-01T09:30")
	assert.Contains(t, out, "scheduled_on")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-09-01T09:30"}`, string(issue.Issue.Metadata))

	out = clitest.RunCLI(t, env, dir, "schedule", ref, "-")
	assert.Contains(t, out, "scheduled_on")
	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestScheduleHonorsIfMatch(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "conditional schedule issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "schedule", "--if-match", "rev-99", ref, "2026-09-01")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	clitest.RunCLI(t, env, dir, "schedule", "--if-match", "1", ref, "2026-09-01")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-09-01"}`, string(issue.Issue.Metadata))
}
