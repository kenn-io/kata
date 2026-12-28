package commands

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestCreate_WithPriority(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)

	out := realdaemon.RunCLI(t, env, dir, "--quiet", "create", "p1 issue", "--priority", "1")
	short := strings.TrimPrefix(strings.TrimSpace(out), "kata#")

	b := realdaemon.FetchIssueViaHTTP(t, env, pid, short)
	require.NotNil(t, b.Issue.Priority)
	assert.Equal(t, int64(1), *b.Issue.Priority)
}

func TestCreate_PriorityOutOfRangeRejectsLocally(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	clitest.ResetFlags(t)
	_, err := realdaemon.RunCLICapture(t, env, dir, "create", "x", "--priority", "5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0 and 4")
}

func TestEdit_PrioritySetClearsAndSets(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	subject := realdaemon.CreateIssue(t, env, pid, "to be prioritized")

	clitest.ResetFlags(t)
	realdaemon.RunCLI(t, env, dir, "edit", subject, "--priority", "0")
	b := realdaemon.FetchIssueViaHTTP(t, env, pid, subject)
	require.NotNil(t, b.Issue.Priority)
	assert.Equal(t, int64(0), *b.Issue.Priority)

	clitest.ResetFlags(t)
	realdaemon.RunCLI(t, env, dir, "edit", subject, "--priority", "-")
	b = realdaemon.FetchIssueViaHTTP(t, env, pid, subject)
	assert.Nil(t, b.Issue.Priority)
}

func TestEdit_PriorityCombinedWithTitle(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	subject := realdaemon.CreateIssue(t, env, pid, "old title")

	clitest.ResetFlags(t)
	realdaemon.RunCLI(t, env, dir, "edit", subject, "--title", "new title", "--priority", "2")

	b := realdaemon.FetchIssueViaHTTP(t, env, pid, subject)
	require.NotNil(t, b.Issue.Priority)
	assert.Equal(t, int64(2), *b.Issue.Priority)
}

func TestEdit_PriorityInvalidValueRejected(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	subject := realdaemon.CreateIssue(t, env, pid, "x")

	clitest.ResetFlags(t)
	_, err := realdaemon.RunCLICapture(t, env, dir, "edit", subject, "--priority", "9")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0 and 4")

	clitest.ResetFlags(t)
	_, err = realdaemon.RunCLICapture(t, env, dir, "edit", subject, "--priority", "abc")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integer 0..4 or '-'")
}

func TestList_FiltersByPriority(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	p0 := realdaemon.CreateIssue(t, env, pid, "p0 issue")
	p2 := realdaemon.CreateIssue(t, env, pid, "p2 issue")
	realdaemon.CreateIssue(t, env, pid, "no prio issue")

	// Set priorities via edit so the list query exercises the priority column.
	clitest.ResetFlags(t)
	realdaemon.RunCLI(t, env, dir, "edit", p0, "--priority", "0")
	clitest.ResetFlags(t)
	realdaemon.RunCLI(t, env, dir, "edit", p2, "--priority", "2")

	clitest.ResetFlags(t)
	out := realdaemon.RunCLI(t, env, dir, "list", "--priority", "0")
	assert.Contains(t, out, "p0 issue")
	assert.NotContains(t, out, "p2 issue")
	assert.NotContains(t, out, "no prio issue")

	clitest.ResetFlags(t)
	out = realdaemon.RunCLI(t, env, dir, "list", "--max-priority", "2")
	assert.Contains(t, out, "p0 issue")
	assert.Contains(t, out, "p2 issue")
	assert.NotContains(t, out, "no prio issue", "max-priority requires priority IS NOT NULL")
}

func TestList_PriorityFlagOutOfRangeRejected(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	clitest.ResetFlags(t)
	_, err := realdaemon.RunCLICapture(t, env, dir, "list", "--priority", "5")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "0 and 4"))
}
