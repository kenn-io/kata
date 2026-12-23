package issuecmd

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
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

// respondThreads answers reads of abc4 with every comment. A thread read
// returns the comment that it names and a reply to it, as the daemon does.
func respondThreads(d *clitest.FakeDaemon, show api.ShowIssueResponse, reply api.CommentOut) {
	body := show.Body
	d.Handle("GET "+fakeIssuePathIn(fakeProjectID, "abc4"), func(w http.ResponseWriter, r *http.Request) {
		thread := r.URL.Query().Get("thread")
		if thread == "" {
			clitest.WriteJSON(w, http.StatusOK, body)
			return
		}
		for _, c := range body.Comments {
			if strings.EqualFold(c.UID, thread) || c.Handle == thread {
				found := body
				found.Comments = []api.CommentOut{c, reply}
				clitest.WriteJSON(w, http.StatusOK, found)
				return
			}
		}
		clitest.WriteJSON(w, http.StatusNotFound, fakeError(http.StatusNotFound, "comment_not_found", "comment not found"))
	})
}

func printedHint(t *testing.T, out string) []string {
	t.Helper()
	hint := regexp.MustCompile(`(?m)^Hint: (.+) prints the issue's newest comment;`).FindStringSubmatch(out)
	require.Len(t, hint, 2, out)
	return printedArgs(t, hint[1])
}

func TestShowCommentFlagReadsOneComment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	issue := fakeStoredIssue("abc4", "Long discussion", func(i *db.Issue) { i.Body = "issue body text" })
	first, second := fakeComment(issue, 1, "first comment"), fakeComment(issue, 2, "second comment")
	respondThreads(d, fakeShow(issue, func(b *api.ShowIssueResponseBody) { b.Comments = []api.CommentOut{first, second} }), fakeComment(issue, 3, "the reply"))

	// The issue body and the other comments, replies included, are left out.
	agent := func(c api.CommentOut) string {
		return "OK show abc4\nIssue: abc4 \"Long discussion\"\nStatus: open\nRevision: 1\nComments:\n" +
			"- uid=" + c.UID + " author=tester handle=" + c.Handle + " issue_uid=" + issue.UID + " issue_short_id=abc4 created_at=" +
			c.CreatedAt.Format("2006-01-02T15:04:05Z") + " author_filter=tester\n```text\n" + c.Body + "\n```\n"
	}
	assert.Equal(t, agent(second), d.Output("--agent", "show", "abc4", "--comment", "last"))
	assert.Equal(t, agent(first), d.Output("--agent", "show", "abc4", "--comment", strings.ToLower(first.UID)))
	assert.Equal(t, agent(second), d.Output("--agent", "show", "abc4", "--comment", second.Handle))
	assert.Equal(t, "abc4  Long discussion  [open]  by tester\n\n--- comments ---\n"+second.Handle+" ("+second.UID+") tester: second comment\n",
		d.Output("show", "abc4", "--comment", "last"))

	// The index's hint is a command that runs as printed, with the workspace
	// the read used, and prints the newest comment.
	index := d.Output("--workspace", d.Dir, "--agent", "show", "abc4", "--comments", "index")
	assert.Contains(t, index, "Comment-Index:\n- handle="+first.Handle+" uid="+first.UID+" author=tester created_at=2026-05-24T12:01:00Z bytes=13 excerpt=\"first comment\"\n")
	hint := printedHint(t, index)
	assert.Equal(t, []string{"show", "--comment", "last", "--workspace", d.Dir, "--agent", "--", "example-project#abc4"}, hint)
	assert.Equal(t, agent(second), d.Output(hint...))

	_, _, err := d.Run("--agent", "show", "abc4", "--comment", "c:zzzzzz")
	assert.Equal(t, `--comment "c:zzzzzz": comment not found`, clitest.RequireCLIError(t, err, cli.ExitNotFound).Message)
}

// A well-formed read that finds nothing is not found, like an unknown handle.
func TestShowCommentLastWithoutComments(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(fakeStoredIssue("abc4", "quiet")))
	_, _, err := d.Run("--agent", "show", "abc4", "--comment", "last")
	assert.Equal(t, "abc4 has no comments", clitest.RequireCLIError(t, err, cli.ExitNotFound).Message)
}

// The project that now holds the issue cannot be shown, so its ref falls back
// to the full UID. The hint must then repeat the reference that worked.
func TestShowAgentIndexHintForAMovedIssueWhoseProjectCannotBeShown(t *testing.T) {
	uid := fakeUID("abc4")
	for _, tc := range []struct {
		name  string
		bound bool
		read  []string
		want  []string
	}{
		{"qualified short ID", false, []string{"example-project#abc4"}, []string{"--agent", "--", "example-project#abc4"}},
		{"UID with --project", false, []string{uid, "--project", fakeProjectName}, []string{"--project", fakeProjectName, "--agent", "--", uid}},
		// The binding resolved the UID, so the hint has to name the project.
		{"UID through the workspace", true, []string{uid}, []string{"--project", fakeProjectName, "--agent", "--", uid}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d *clitest.FakeDaemon
			if tc.bound {
				d = newBoundFakeDaemon(t)
			} else {
				d = newFakeDaemon(t)
				respondResolve(d, fakeProjectName)
			}
			moved := fakeStoredIssue("abc4", "moved issue", func(i *db.Issue) { i.ProjectID, i.ShortID = fakeTargetID, "gabc4" })
			body := fakeShow(moved, func(b *api.ShowIssueResponseBody) {
				b.Comments = []api.CommentOut{fakeComment(moved, 1, "first comment"), fakeComment(moved, 2, "second comment")}
			})
			for _, ref := range []string{"abc4", uid} {
				d.Respond("GET "+fakeIssuePathIn(fakeProjectID, ref), body)
			}
			d.RespondStatus(fmt.Sprintf("GET /api/v1/projects/%d", fakeTargetID), http.StatusServiceUnavailable, fakeError(http.StatusServiceUnavailable, "unavailable", "unavailable"))

			out := d.Output(append([]string{"--agent", "show", "--comments", "index"}, tc.read...)...)
			assert.True(t, strings.HasPrefix(out, "OK show "+uid+"\n"), out)
			hint := printedHint(t, out)
			assert.Equal(t, append([]string{"show", "--comment", "last"}, tc.want...), hint)
			assert.Contains(t, d.Output(hint...), "second comment")
		})
	}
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

func TestShowCommentFlagsRejectStructuredAndCombinedSelections(t *testing.T) {
	uid := fakeComment(fakeStoredIssue("abc4", ""), 1, "").UID
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--json", "--comments", "index"}, "--comments and --comment need human or agent output; --json always prints every comment"},
		{[]string{"--json", "--comment", "last"}, "--comments and --comment need human or agent output; --json always prints every comment"},
		{[]string{"--comments", "some"}, "--comments must be all, index or none"},
		{[]string{"--comment", "last", "--thread", uid}, "--comment cannot be combined with --thread"},
		{[]string{"--comment", "last", "--inbound=tester"}, "--comment cannot be combined with --inbound"},
		{[]string{"--comment", "last", "--kind", "reply"}, "--comment cannot be combined with --kind"},
		{[]string{"--comment", "last", "--since", uid}, "--comment cannot be combined with --since"},
		{[]string{"--comment", "last", "--comments", "index"}, "--comment cannot be combined with --comments"},
		// An empty reference (say, an unset shell variable) is refused rather
		// than read as no --comment at all.
		{[]string{"--comment", "", "--comments", "index"}, "--comment needs a comment reference, or last for the newest"},
		{[]string{"--comment", "zzzzzz"}, `--comment "zzzzzz": `},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"show", "abc4"}, tc.args...)...)
			assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitUsage).Message, tc.want)
		})
	}
}

func TestShowCommentsIndexInHumanOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	issue := fakeStoredIssue("abc4", "Long discussion")
	c := fakeComment(issue, 1, "a comment worth indexing\nwith a second line")
	respondShow(d, fakeShow(issue, func(b *api.ShowIssueResponseBody) { b.Comments = []api.CommentOut{c} }))

	assert.Equal(t, "abc4  Long discussion  [open]  by tester\n\n--- comment index ---\n"+
		c.Handle+"  tester  2026-05-24T12:01:00Z  43 bytes  a comment worth indexing\n", d.Output("show", "abc4", "--comments", "index"))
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
	args := printedArgs(t, next)
	require.GreaterOrEqual(t, len(args), 3)
	assert.Equal(t, []string{"show", "--since"}, args[:2])
	assert.Equal(t, []string{"--agent", "--thread", root[0].UID, "--", issue.ShortID}, args[len(args)-5:])

	rest := realdaemon.RunCLI(t, env, dir, args...)
	assert.Contains(t, rest, "reply 50")
	assert.Contains(t, rest, "reply 51")
	assert.NotContains(t, rest, "reply 49")
}

func TestShowAgentWrapsInOMPAndWarnsOnBadSettings(t *testing.T) {
	d := newBoundFakeDaemon(t)
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("OMPCODE", "1")
	t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "100")
	paragraph := strings.TrimSpace(strings.Repeat("alpha beta gamma ", 400)) // 6,799 bytes on one line
	issue := fakeStoredIssue("abc4", "Long discussion", func(i *db.Issue) { i.Body = paragraph })
	respondShow(d, fakeShow(issue, func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{fakeComment(issue, 1, paragraph), fakeComment(issue, 2, paragraph), fakeComment(issue, 3, "short last comment")}
	}))

	out, stderr, err := d.Run("--agent", "show", "abc4")

	require.NoError(t, err)
	assert.Contains(t, stderr, `warning: ignoring KATA_AGENT_INDEX_THRESHOLD="100"`)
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
