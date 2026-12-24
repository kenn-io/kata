package endtoend

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func createShowFlagsIssue(t *testing.T, env *testenv.Env, pid int64, body string, comments ...string) (db.Issue, []db.Comment) {
	t.Helper()
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "Long discussion", Body: body, Author: "tester",
	})
	require.NoError(t, err)
	created := make([]db.Comment, 0, len(comments))
	for _, text := range comments {
		c, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: text})
		require.NoError(t, err)
		created = append(created, c)
	}
	return issue, created
}

func TestShowCommentFlagReadsAnotherIssuesReplyFromTheIndex(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "body", "question here")
	other, _ := createShowFlagsIssue(t, env, pid, "other body")
	_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: other.ID, Author: "responder", Body: "answer from the other issue",
		ReplyToUID: root[0].UID, ReplyKind: "reply",
	})
	require.NoError(t, err)

	index := realdaemon.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--thread", root[0].UID, "--comments", "index")
	handle := regexp.MustCompile(`(?m)^- handle=(` + other.ShortID + `:[0-9a-z]+) `).FindStringSubmatch(index)
	require.Len(t, handle, 2, index)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", handle[1])
	assert.Contains(t, out, "answer from the other issue")
	assert.NotContains(t, out, "question here")
}

func TestShowAgentThreadCapNextContinuesTheThread(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "body", "thread root")
	for i := 1; i <= 51; i++ {
		_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: issue.ID, Author: "tester", Body: fmt.Sprintf("reply %02d", i),
			ReplyToUID: root[0].UID, ReplyKind: "reply",
		})
		require.NoError(t, err)
	}

	out := realdaemon.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--thread", root[0].UID)

	require.Contains(t, out, "\nComments truncated: true\nNext: ")
	assert.Contains(t, out, "reply 49")
	assert.NotContains(t, out, "reply 50")
	next := out[strings.Index(out, "Next: ")+len("Next: "):]
	next = next[:strings.IndexByte(next+"\n", '\n')]
	args := clitest.PrintedArgs(t, next)
	require.GreaterOrEqual(t, len(args), 3)
	assert.Equal(t, []string{"show", "--since"}, args[:2])
	assert.Equal(t, []string{"--agent", "--thread", root[0].UID, "--", issue.ShortID}, args[len(args)-5:])

	rest := realdaemon.RunCLI(t, env, dir, args...)
	assert.Contains(t, rest, "reply 50")
	assert.Contains(t, rest, "reply 51")
	assert.NotContains(t, rest, "reply 49")
}
