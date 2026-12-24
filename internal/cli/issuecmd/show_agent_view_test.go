package issuecmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/commentref"
)

// agentViewFixture is an issue with a long one-paragraph body and three
// comments of 2,000 bytes each; the second answers the first.
func agentViewFixture() showResponseForCLI {
	b := showResponseForCLI{}
	b.Issue.UID = "01JAAAAAAAAAAAAAAAAAAAAAAA"
	b.Issue.ShortID = "abc4"
	b.Issue.Title = "Long thread"
	b.Issue.Status = "open"
	b.Issue.Body = strings.Repeat("The callback can submit twice after the redirect. ", 20)
	for i, who := range []string{"alice", "bob", "carol"} {
		suffix := strings.Repeat(string(rune('a'+i)), 6)
		c := cliShowComment{
			UID:       "01JCCCCCCCCCCCCCCCCC" + strings.ToUpper(suffix),
			Author:    who,
			Handle:    "c:" + suffix,
			IssueUID:  b.Issue.UID,
			CreatedAt: "2026-12-14T10:0" + string(rune('0'+i)) + ":00Z",
			Body:      who + " reports:" + strings.Repeat(" x", 991) + "\nsecond line",
		}
		b.Comments = append(b.Comments, c)
	}
	b.Comments[1].Reply = &commentref.Link{Kind: "confirm", UID: b.Comments[0].UID, Handle: "c:aaaaaa"}
	return b
}

func renderAgentView(t *testing.T, b showResponseForCLI, view showView) string {
	t.Helper()
	var out strings.Builder
	require.NoError(t, printShowAgent(&out, b, "example-project", "show", view))
	return out.String()
}

func TestPrintShowAgentWrapsBlocksAndMarksThem(t *testing.T) {
	b := agentViewFixture()
	b.Comments[2].Body = "short reply"

	out := renderAgentView(t, b, showView{agent: cli.AgentOutputSettings{LineWidth: 80}})

	assert.Contains(t, out, "Body:\nBody-Wrapped: true\n```text\nThe callback can submit twice after the redirect. The callback can submit twice\nafter")
	assert.Contains(t, out, "Body-Wrapped: true\n```text\nalice reports:")
	assert.Contains(t, out, "\n```text\nshort reply\n```\n")
	assert.NotContains(t, out, "Body-Wrapped: true\n```text\nshort reply")
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "- uid=") && !strings.HasPrefix(line, "reply ") { // field rows stay whole
			assert.LessOrEqual(t, len(line), 80, "line %q", line)
		}
	}

	unwrapped := renderAgentView(t, b, showView{})
	assert.NotContains(t, unwrapped, "Body-Wrapped")
	assert.Contains(t, unwrapped, "```text\n"+b.Issue.Body+"\n```\n")
}

func TestPrintShowAgentAddsIndexOnlyAboveThreshold(t *testing.T) {
	b := agentViewFixture()
	// Each excerpt is the first 80 bytes of the comment's first line.
	wantIndex := "Comment-Index:\n" +
		"- handle=c:aaaaaa uid=01JCCCCCCCCCCCCCCCCCAAAAAA author=alice created_at=2026-12-14T10:00:00Z bytes=2008 excerpt=\"alice reports:" + strings.Repeat(" x", 33) + "\"\n" +
		"- handle=c:bbbbbb uid=01JCCCCCCCCCCCCCCCCCBBBBBB author=bob created_at=2026-12-14T10:01:00Z bytes=2006 reply_kind=confirm reply_to=c:aaaaaa excerpt=\"bob reports:" + strings.Repeat(" x", 34) + "\"\n" +
		"- handle=c:cccccc uid=01JCCCCCCCCCCCCCCCCCCCCCCC author=carol created_at=2026-12-14T10:02:00Z bytes=2008 excerpt=\"carol reports:" + strings.Repeat(" x", 33) + "\"\n" +
		"Hint: kata show --comment last -- abc4 prints the issue's newest comment; put a handle from this index in place of last to read another\n"
	newest := "kata show --comment last -- abc4"

	over := renderAgentView(t, b, showView{newest: newest, agent: cli.AgentOutputSettings{IndexThreshold: 4096}})
	require.Contains(t, over, wantIndex)
	assert.Less(t, strings.Index(over, "Body:\n"), strings.Index(over, "Comment-Index:\n"))
	assert.Less(t, strings.Index(over, "Comment-Index:\n"), strings.Index(over, "Comments:\n"))
	assert.Contains(t, over, "alice reports:"+strings.Repeat(" x", 991)+"\nsecond line\n```")

	for _, threshold := range []int{0, 1 << 20} {
		assert.NotContains(t, renderAgentView(t, b, showView{agent: cli.AgentOutputSettings{IndexThreshold: threshold}}), "Comment-Index:")
	}
	// The threshold is the largest record that gets no index.
	size := len(renderAgentView(t, b, showView{}))
	assert.NotContains(t, renderAgentView(t, b, showView{agent: cli.AgentOutputSettings{IndexThreshold: size}}), "Comment-Index:")
	assert.Contains(t, renderAgentView(t, b, showView{agent: cli.AgentOutputSettings{IndexThreshold: size - 1}}), "Comment-Index:")

	indexOnly := renderAgentView(t, b, showView{comments: "index", newest: newest, agent: cli.AgentOutputSettings{IndexThreshold: 1 << 20}})
	assert.Contains(t, indexOnly, wantIndex)
	assert.NotContains(t, indexOnly, "Comments:\n")
	assert.NotContains(t, indexOnly, "second line")
}

func TestPrintShowAgentIndexShowsEditsAndStaleConfirmations(t *testing.T) {
	b := agentViewFixture()
	carol := b.Comments[2]
	b.Comments = b.Comments[:2]
	b.Comments[0].Body = "Deploy\nSwitch to version 12"
	b.Comments[1].Body = "Confirmed 12\nThe staging health check passed on version 12."
	view := showView{comments: "index"}
	before := renderAgentView(t, b, view)
	assert.Contains(t, before, "bytes=27 excerpt=Deploy\n")
	assert.Contains(t, before, "reply_kind=confirm reply_to=c:aaaaaa excerpt=\"Confirmed 12\"\n")

	// The correction preserves both the byte count and the first line.
	b.Comments[0].Body = "Deploy\nSwitch to version 35"
	b.Comments[0].EditedAt = "2026-12-14T10:01:30Z"
	link := *b.Comments[1].Reply
	b.Comments[1].Reply.TargetEdited = true
	b.Comments[1].Body = "Confirmed 12\nBoth staging nodes passed the health check on version 12."
	b.Comments[1].EditedAt = "2026-12-14T10:01:45Z"
	carol.Body = "Confirmed 35\nThe staging health check passed on version 35."
	carol.Reply = &link
	b.Comments = append(b.Comments, carol)

	after := renderAgentView(t, b, view)
	assert.Contains(t, after, "bytes=27 excerpt=Deploy edited_at=2026-12-14T10:01:30Z\n")
	assert.Contains(t, after, "reply_kind=confirm reply_to=c:aaaaaa excerpt=\"Confirmed 12\" edited_at=2026-12-14T10:01:45Z target_edited=true\n")
	assert.Contains(t, after, "reply_kind=confirm reply_to=c:aaaaaa excerpt=\"Confirmed 35\"\n")
}

func TestPrintShowAgentCommentSelections(t *testing.T) {
	b := agentViewFixture()

	none := renderAgentView(t, b, showView{comments: "none", agent: cli.AgentOutputSettings{IndexThreshold: 4096}})
	assert.Contains(t, none, "Body:\n```text\nThe callback")
	assert.NotContains(t, none, "Comment-Index:")
	assert.NotContains(t, none, "Comments:")

	// One comment over the threshold needs no index pointing back at itself.
	b.Comments = b.Comments[:1]
	b.Comments[0].Body = strings.Repeat("y ", 10000)
	one := renderAgentView(t, b, showView{oneComment: true, agent: cli.AgentOutputSettings{IndexThreshold: 4096}})
	assert.NotContains(t, one, "Body:")
	assert.NotContains(t, one, "Comment-Index:")
	assert.Contains(t, one, "Comments:\n- uid=01JCCCCCCCCCCCCCCCCCAAAAAA author=alice")
}

func TestThreadNextSinceSkipsARootSortedLast(t *testing.T) {
	// Federation can give the root a later timestamp than its replies; the
	// daemon then keeps it as the last comment of the capped page, and a
	// --since at the root would skip the replies it left out.
	b := agentViewFixture()

	assert.Equal(t, "c:bbbbbb", threadNextSince(b, "example-project", "c:cccccc"))
	assert.Equal(t, "c:cccccc", threadNextSince(b, "example-project", "c:aaaaaa"))

	// A moved issue: the ref named its old project, the thread its current one.
	for i := range b.Comments {
		b.Comments[i].IssueShortID = "abc4"
	}
	assert.Equal(t, "c:bbbbbb", threadNextSince(b, "old-project", "new-project#abc4:cccccc"))
}
