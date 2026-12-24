package commands

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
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

func TestShowCommentFlagReadsOneComment(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, comments := createShowFlagsIssue(t, env, pid, "issue body text", "first comment", "second comment")

	last := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", "last")
	assert.True(t, strings.HasPrefix(last, "OK show "+issue.ShortID+"\n"))
	assert.Contains(t, last, "```text\nsecond comment\n```")
	assert.NotContains(t, last, "first comment")
	assert.NotContains(t, last, "issue body text")

	first := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", strings.ToLower(comments[0].UID))
	assert.Contains(t, first, "first comment")
	assert.NotContains(t, first, "second comment")

	// The handle the index prints reads the same comment.
	index := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comments", "index")
	handle := regexp.MustCompile(`(?m)^- handle=(c:[0-9a-z]+) uid=` + comments[1].UID).FindStringSubmatch(index)
	require.Len(t, handle, 2, index)
	second := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", handle[1])
	assert.Contains(t, second, "second comment")
	assert.NotContains(t, second, "first comment")

	// The index's hint is a command that runs as printed, with the workspace
	// the read used, and prints the newest comment.
	hint := regexp.MustCompile(`(?m)^Hint: (.+) prints the issue's newest comment;`).FindStringSubmatch(index)
	require.Len(t, hint, 2, index)
	args := retryShellArgs(t, hint[1])
	require.Len(t, args, 8)
	assert.Equal(t, []string{"show", "--comment", "last", "--workspace", dir, "--agent", "--"}, args[:7])
	assert.True(t, strings.HasSuffix(args[7], "#"+issue.ShortID), "the issue is named with its project: %q", args[7])
	newest := clitest.RunCLI(t, env, dir, args...)
	assert.Contains(t, newest, "second comment")
	assert.NotContains(t, newest, "first comment")

	human := clitest.RunCLI(t, env, dir, "show", issue.ShortID, "--comment", "last")
	assert.Contains(t, human, "second comment")
	assert.NotContains(t, human, "first comment")
	assert.NotContains(t, human, "issue body text")

	_, err := clitest.RunCLICapture(t, env, dir, "--agent", "show", issue.ShortID, "--comment", "c:zzzzzz")
	cliErr := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, cliErr.Message, `"c:zzzzzz"`)

	_, err = clitest.RunCLICapture(t, env, dir, "--agent", "show", issue.ShortID, "--comment", "zzzzzz")
	cliErr = clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, cliErr.Message, `"zzzzzz"`)

	// A well-formed read that finds nothing is not found, like an unknown handle.
	quiet, _ := createShowFlagsIssue(t, env, pid, "no discussion yet")
	_, err = clitest.RunCLICapture(t, env, dir, "--agent", "show", quiet.ShortID, "--comment", "last")
	cliErr = clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Contains(t, cliErr.Message, "has no comments")
}

func TestShowCommentFlagLeavesOutTheCommentsReplies(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "body", "question here")
	_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID, Author: "responder", Body: "the reply", ReplyToUID: root[0].UID, ReplyKind: "reply",
	})
	require.NoError(t, err)

	out := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", root[0].UID)

	assert.Contains(t, out, "question here")
	assert.NotContains(t, out, "the reply")
}

func TestShowAgentIndexHintForAMovedIssueWhoseProjectCannotBeShown(t *testing.T) {
	env, bound, pid := clitest.SetupCLIWorkspace(t)
	team, err := env.DB.CreateProject(t.Context(), "team-project")
	require.NoError(t, err)
	issue, _ := createShowFlagsIssue(t, env, pid, "body", "first comment", "second comment")
	// team-project already holds the issue's short ID, so the move gives the
	// issue a longer one there.
	_, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: team.ID, Title: "Same suffix", Author: "tester",
		UID: issue.UID[:10] + "ZZZZZZZZZZZZ" + issue.UID[22:],
	})
	require.NoError(t, err)
	clitest.RunCLI(t, env, bound, "move", issue.ShortID, team.Name)
	moved, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotEqual(t, issue.ShortID, moved.ShortID)
	// The moved issue's current project cannot be shown, so its ref falls back
	// to the full UID. The reads run from a folder bound to no project, so only
	// the hint itself can name where the issue is.
	dir := t.TempDir()
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/"+clitest.Itoa(team.ID) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		r.Host = target.Host
		r.Header["X-Forwarded-For"] = nil
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	proxied := *env
	proxied.URL = server.URL

	for _, tc := range []struct {
		name string
		from string
		read []string
	}{
		{"qualified short ID", dir, []string{"kata#" + issue.ShortID}},
		{"UID with --project", dir, []string{issue.UID, "--project", "kata"}},
		// The binding resolved the UID, so the hint has to name the project.
		{"UID through the workspace", bound, []string{issue.UID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := clitest.RunCLI(t, &proxied, tc.from, append([]string{"--agent", "show", "--comments", "index"}, tc.read...)...)

			hint := regexp.MustCompile(`(?m)^Hint: (.+) prints the issue's newest comment;`).FindStringSubmatch(out)
			require.Len(t, hint, 2, out)
			args := retryShellArgs(t, hint[1])
			assert.Equal(t, tc.read[0], args[len(args)-1])
			if tc.read[0] == issue.UID {
				project := slices.Index(args, "--project")
				require.GreaterOrEqual(t, project, 0, "the hint names the project the read resolved through: %q", args)
				assert.Equal(t, "kata", args[project+1])
			}
			newest := clitest.RunCLI(t, env, dir, args...)
			assert.Contains(t, newest, "second comment")
		})
	}
}

func TestShowCommentFlagReadsAnotherIssuesReplyFromTheIndex(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "body", "question here")
	other, _ := createShowFlagsIssue(t, env, pid, "other body")
	_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: other.ID, Author: "responder", Body: "answer from the other issue",
		ReplyToUID: root[0].UID, ReplyKind: "reply",
	})
	require.NoError(t, err)

	index := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--thread", root[0].UID, "--comments", "index")
	handle := regexp.MustCompile(`(?m)^- handle=(` + other.ShortID + `:[0-9a-z]+) `).FindStringSubmatch(index)
	require.Len(t, handle, 2, index)

	out := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--comment", handle[1])
	assert.Contains(t, out, "answer from the other issue")
	assert.NotContains(t, out, "question here")
}

func TestShowCommentFlagsRejectStructuredAndCombinedSelections(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, comments := createShowFlagsIssue(t, env, pid, "body", "only comment")

	for _, args := range [][]string{
		{"--json", "show", issue.ShortID, "--comments", "index"},
		{"--json", "show", issue.ShortID, "--comment", "last"},
		{"show", issue.ShortID, "--comments", "some"},
	} {
		_, err := clitest.RunCLICapture(t, env, dir, args...)
		cliErr := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Contains(t, cliErr.Message, "--comment", "args %v", args)
	}

	for _, other := range [][]string{
		{"--thread", comments[0].UID}, {"--inbound=tester"}, {"--kind", "reply"},
		{"--since", comments[0].UID}, {"--comments", "index"},
	} {
		_, err := clitest.RunCLICapture(t, env, dir, append([]string{"show", issue.ShortID, "--comment", "last"}, other...)...)
		cliErr := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equal(t, "--comment cannot be combined with "+strings.SplitN(other[0], "=", 2)[0], cliErr.Message)
	}

	// An empty reference (say, an unset shell variable) is refused rather
	// than read as no --comment at all.
	_, err := clitest.RunCLICapture(t, env, dir, "show", issue.ShortID, "--comment", "", "--comments", "index")
	cliErr := clitest.RequireCLIError(t, err, cli.ExitUsage)
	assert.Contains(t, cliErr.Message, "--comment needs a comment reference")
}

func TestShowCommentsIndexInHumanOutput(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, _ := createShowFlagsIssue(t, env, pid, "body", "a comment worth indexing\nwith a second line")

	out := clitest.RunCLI(t, env, dir, "show", issue.ShortID, "--comments", "index")

	assert.Contains(t, out, "--- comment index ---")
	assert.Regexp(t, `(?m)^c:[0-9a-z]{6,26}  tester  \S+  43 bytes  a comment worth indexing$`, out)
	assert.NotContains(t, out, "with a second line")
}

func TestShowAgentThreadCapNextContinuesTheThread(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, root := createShowFlagsIssue(t, env, pid, "body", "thread root")
	for i := 1; i <= 51; i++ {
		_, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: issue.ID, Author: "tester", Body: fmt.Sprintf("reply %02d", i),
			ReplyToUID: root[0].UID, ReplyKind: "reply",
		})
		require.NoError(t, err)
	}

	out := clitest.RunCLI(t, env, dir, "--agent", "show", issue.ShortID, "--thread", root[0].UID)

	require.Contains(t, out, "\nComments truncated: true\nNext: ")
	assert.Contains(t, out, "reply 49")
	assert.NotContains(t, out, "reply 50")
	next := out[strings.Index(out, "Next: ")+len("Next: "):]
	next = next[:strings.IndexByte(next+"\n", '\n')]
	args := retryShellArgs(t, next)
	require.GreaterOrEqual(t, len(args), 3)
	assert.Equal(t, []string{"show", "--since"}, args[:2])
	assert.Equal(t, []string{"--agent", "--thread", root[0].UID, "--", issue.ShortID}, args[len(args)-5:])

	rest := clitest.RunCLI(t, env, dir, args...)
	assert.Contains(t, rest, "reply 50")
	assert.Contains(t, rest, "reply 51")
	assert.NotContains(t, rest, "reply 49")
}

func TestShowAgentWrapsInOMPAndWarnsOnBadSettings(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	t.Setenv("KATA_HOME", t.TempDir())
	paragraph := strings.TrimSpace(strings.Repeat("alpha beta gamma ", 400)) // 6,799 bytes on one line
	issue, _ := createShowFlagsIssue(t, env, pid, paragraph, paragraph, paragraph, "short last comment")
	t.Setenv("OMPCODE", "1")
	t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "100")

	out, err := clitest.RunCLICapture(t, env, dir, "--agent", "show", issue.ShortID)

	require.NoError(t, err)
	assert.Contains(t, out, `warning: ignoring KATA_AGENT_INDEX_THRESHOLD="100"`)
	assert.Contains(t, out, "Comment-Index:\n")
	assert.Contains(t, out, "Body-Wrapped: true\n")
	assert.Contains(t, out, "short last comment")
	words := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "- ") { // field rows (and index excerpts) stay whole
			continue
		}
		assert.LessOrEqual(t, len(line), 720, "line %q", line)
		words += strings.Count(line, "alpha")
	}
	assert.Equal(t, 3*400, words, "every word of the body and both long comments is printed")
}
