package endtoend

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestComment_MessageShorthandAppendsToIssue(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "x")

	realdaemon.RunCLI(t, env, dir, "comment", short, "-m", "looks good")

	issue := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	assert.Equal(t, "looks good", issue.Comments[0].Body)
}

func TestComment_EditUpdatesExistingCommentByUID(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "x")
	realdaemon.RunCLI(t, env, dir, "comment", short, "--body", "token=leaked")
	issue := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, issue.Comments, 1)
	commentUID := issue.Comments[0].UID
	require.NotEmpty(t, commentUID)

	out := realdaemon.RunCLI(t, env, dir, "comment", "edit", short, commentUID, "--body", "[redacted]")
	assert.True(t, strings.Contains(out, "comment edited") || strings.Contains(out, "comment"))

	updated := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, short)
	require.Len(t, updated.Comments, 1)
	assert.Equal(t, commentUID, updated.Comments[0].UID)
	assert.Equal(t, "[redacted]", updated.Comments[0].Body)
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "show", short), "token=leaked")
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", short), commentUID)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "--agent", "show", short), "uid="+commentUID)
}
