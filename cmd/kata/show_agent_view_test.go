package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			UID:       "01JCCCCCCCCCCCCCCCCCCC" + strings.ToUpper(strings.Repeat(string(rune('a'+i)), 4)),
			Author:    who,
			Handle:    "c:" + suffix,
			IssueUID:  b.Issue.UID,
			CreatedAt: "2026-12-14T10:0" + string(rune('0'+i)) + ":00Z",
			Body:      who + " reports:" + strings.Repeat(" x", 991) + "\nsecond line",
		}
		b.Comments = append(b.Comments, c)
	}
	b.Comments[1].Reply = &commentref.Link{Kind: "answer", Handle: "c:aaaaaa"}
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

	out := renderAgentView(t, b, showView{agent: agentOutputSettings{lineWidth: 80}})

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
		"- handle=c:aaaaaa uid=01JCCCCCCCCCCCCCCCCCCCAAAA author=alice created_at=2026-12-14T10:00:00Z bytes=2008 excerpt=\"alice reports:" + strings.Repeat(" x", 33) + "\"\n" +
		"- handle=c:bbbbbb uid=01JCCCCCCCCCCCCCCCCCCCBBBB author=bob created_at=2026-12-14T10:01:00Z bytes=2006 reply_kind=answer reply_to=c:aaaaaa excerpt=\"bob reports:" + strings.Repeat(" x", 34) + "\"\n" +
		"- handle=c:cccccc uid=01JCCCCCCCCCCCCCCCCCCCCCCC author=carol created_at=2026-12-14T10:02:00Z bytes=2008 excerpt=\"carol reports:" + strings.Repeat(" x", 33) + "\"\n" +
		"Hint: read one comment with --comment <handle>, or the newest with --comment last\n"

	over := renderAgentView(t, b, showView{agent: agentOutputSettings{indexThreshold: 4096}})
	require.Contains(t, over, wantIndex)
	assert.Less(t, strings.Index(over, "Body:\n"), strings.Index(over, "Comment-Index:\n"))
	assert.Less(t, strings.Index(over, "Comment-Index:\n"), strings.Index(over, "Comments:\n"))
	assert.Contains(t, over, "alice reports:"+strings.Repeat(" x", 991)+"\nsecond line\n```")

	for _, threshold := range []int{0, 1 << 20} {
		assert.NotContains(t, renderAgentView(t, b, showView{agent: agentOutputSettings{indexThreshold: threshold}}), "Comment-Index:")
	}

	indexOnly := renderAgentView(t, b, showView{comments: "index", agent: agentOutputSettings{indexThreshold: 1 << 20}})
	assert.Contains(t, indexOnly, wantIndex)
	assert.NotContains(t, indexOnly, "Comments:\n")
	assert.NotContains(t, indexOnly, "second line")
}

func TestPrintShowAgentCommentSelections(t *testing.T) {
	b := agentViewFixture()

	none := renderAgentView(t, b, showView{comments: "none", agent: agentOutputSettings{indexThreshold: 4096}})
	assert.Contains(t, none, "Body:\n```text\nThe callback")
	assert.NotContains(t, none, "Comment-Index:")
	assert.NotContains(t, none, "Comments:")

	b.Comments = b.Comments[2:]
	one := renderAgentView(t, b, showView{oneComment: true})
	assert.NotContains(t, one, "Body:")
	assert.NotContains(t, one, "The callback")
	assert.Contains(t, one, "Comments:\n- uid=01JCCCCCCCCCCCCCCCCCCCCCCC author=carol")
}

func TestPrintShowAgentThreadCapPrintsNext(t *testing.T) {
	b := agentViewFixture()
	b.CommentsTruncated = true

	out := renderAgentView(t, b, showView{next: "kata show --since c:cccccc --agent --thread c:aaaaaa -- abc4"})

	assert.Contains(t, out, "\nComments truncated: true\nNext: kata show --since c:cccccc --agent --thread c:aaaaaa -- abc4\n")
}
