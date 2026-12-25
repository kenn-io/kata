package cli

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapAgentTextWrapsProseAtSpaces(t *testing.T) {
	in := "The quick brown fox jumps over the lazy dog and keeps running far away."

	out, wrapped := wrapAgentText(in, 40)

	assert.True(t, wrapped)
	assert.Equal(t, "The quick brown fox jumps over the lazy\ndog and keeps running far away.", out)
}

func TestWrapAgentTextKeepsListAndQuotePrefixes(t *testing.T) {
	list, wrapped := wrapAgentText("- alpha beta gamma delta epsilon zeta eta theta iota kappa", 30)
	assert.True(t, wrapped)
	assert.Equal(t, "- alpha beta gamma delta\n  epsilon zeta eta theta iota\n  kappa", list)

	quote, wrapped := wrapAgentText("> one two three four five six seven eight nine ten", 25)
	assert.True(t, wrapped)
	assert.Equal(t, "> one two three four five\n> six seven eight nine\n> ten", quote)
}

func TestWrapAgentTextSplitsUnwrappableLinesWithMarker(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"fenced code": {
			in:   "```\necho one two three four five six seven eight nine\n```",
			want: "```\necho one two three four fi ⏎\nve six seven eight nine\n```",
		},
		"fence inside list item": {
			in:   "- step\n\n  ```\n  echo one two three four five six seven\n  ```",
			want: "- step\n\n  ```\n  echo one two three four  ⏎\nfive six seven\n  ```",
		},
		"heading": {
			in:   "# alpha beta gamma delta epsilon zeta",
			want: "# alpha beta gamma delta e ⏎\npsilon zeta",
		},
		"table row": {
			in:   "| a | b |\n|---|---|\n| one two three | four five six seven |",
			want: "| a | b |\n|---|---|\n| one two three | four fiv ⏎\ne six seven |",
		},
		"indented code": {
			in:   "text\n\n    echo one two three four five six seven",
			want: "text\n\n    echo one two three fou ⏎\nr five six seven",
		},
		"HTML block": {
			in:   "<div>\none two three four five six seven eight\n</div>",
			want: "<div>\none two three four five si ⏎\nx seven eight\n</div>",
		},
		"link reference definition": {
			in:   "[ref]: https://example.com/a/b/c/d/e \"some title\"",
			want: "[ref]: https://example.com ⏎\n/a/b/c/d/e \"some title\"",
		},
		"fence closed by a longer fence": {
			in:   "````\n```\necho one two three four five six seven\n````",
			want: "````\n```\necho one two three four fi ⏎\nve six seven\n````",
		},
		"long word in prose": {
			in:   "see https://example.com/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa now",
			want: "see\nhttps://example.com/aaaaaa ⏎\naaaaaaaaaaaaaaaaaaaaaaaaaa ⏎\naaaaaaaa now",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, wrapped := wrapAgentText(tc.in, 30)
			assert.True(t, wrapped)
			assert.Equal(t, tc.want, out)
			assert.Equal(t, strings.Fields(tc.in), strings.Fields(strings.ReplaceAll(out, " ⏎\n", "")), "removing the markers restores the words")
		})
	}
}

func TestWrapAgentTextNeverStartsABlockOnAWrappedLine(t *testing.T) {
	// Each next word would begin a quote, list item, heading, fence, ordered
	// list, setext underline or HTML block if it started a line, which would
	// end the paragraph; the wrap breaks one word earlier instead.
	for _, word := range []string{">", "-", "*", "+", "#", "```", "1.", "2)", "=", "<div>", "|"} {
		t.Run(word, func(t *testing.T) {
			in := "aaaa bbbb cccc dddd eeee ffff " + word + " gggg hhhh"

			out, wrapped := wrapAgentText(in, 30)

			assert.True(t, wrapped)
			assert.Equal(t, "aaaa bbbb cccc dddd eeee\nffff "+word+" gggg hhhh", out)
		})
	}
}

func TestWrapAgentTextSplitsWhenAWrapWouldChangeTheRendering(t *testing.T) {
	// A link destination in angle brackets cannot hold a line ending, so a
	// soft break inside it would turn the link into text; the line is split
	// with the marker instead.
	in := "aaaa bbbb cccc dddd [x](<a b.md>)"

	out, wrapped := wrapAgentText(in, 30)

	assert.True(t, wrapped)
	assert.Equal(t, "aaaa bbbb cccc dddd [x](<a ⏎\n b.md>)", out)
}

func TestWrapAgentTextWrapsProseAndSplitsCodeInOneBody(t *testing.T) {
	in := "The quick brown fox jumps over the lazy dog and keeps running far away.\n\n```\necho one two three four five six seven eight nine ten eleven\n```"

	out, wrapped := wrapAgentText(in, 40)

	assert.True(t, wrapped)
	assert.Equal(t, "The quick brown fox jumps over the lazy\ndog and keeps running far away.\n\n```\necho one two three four five six sev ⏎\nen eight nine ten eleven\n```", out)
}

func TestWrapAgentTextKeepsSoftWrapsBesideTextEndingInAMarker(t *testing.T) {
	// A pasted, already split excerpt keeps its " ⏎" lines; the paragraph
	// after it still wraps at spaces.
	words := strings.TrimSpace(strings.Repeat("word ", 30))

	out, wrapped := wrapAgentText("out ⏎\nmore\n\n"+words, 80)

	assert.True(t, wrapped)
	assert.Equal(t, "out ⏎\nmore\n\n"+words[:79]+"\n"+words[80:], out)
}

func TestWrapAgentTextKeepsALinesOwnMarkerOnIt(t *testing.T) {
	// A quoted piece of earlier split output ends in its own " ⏎": no break
	// moves that marker to a line of its own, and the body's other paragraphs
	// still wrap at spaces.
	words := strings.TrimSpace(strings.Repeat("word ", 200))

	out, wrapped := wrapAgentText("> "+strings.Repeat("a", 716)+" ⏎\n> next\n\n"+words, 720)

	assert.True(t, wrapped)
	assert.Equal(t, "> "+strings.Repeat("a", 714)+" ⏎\naa ⏎\n> next\n\n"+words[:719]+"\n"+words[720:], out)
}

func TestWrapAgentTextSplitsADeeplyNestedLineAndStillWrapsProse(t *testing.T) {
	// A prefix that leaves less than 20 bytes of room gets marker splits; that
	// alone must not stop the rest of the body from wrapping at spaces.
	deep := strings.Repeat("> ", 31) + strings.Repeat("x", 40)
	words := strings.TrimSpace(strings.Repeat("word ", 30))

	out, wrapped := wrapAgentText(deep+"\n\n"+words, 80)

	assert.True(t, wrapped)
	assert.Equal(t, deep[:76]+" ⏎\n"+deep[76:]+"\n\n"+words[:79]+"\n"+words[80:], out)
}

func TestWrapAgentTextDoesNotBreakBeforeATab(t *testing.T) {
	// A continuation line's leading tab is dropped when Markdown joins the
	// lines, which would change the text of a code span.
	out, wrapped := wrapAgentText("aaaa bbbb cccc dddd eeee ffff \tgggg hhhh", 30)

	assert.True(t, wrapped)
	assert.Equal(t, "aaaa bbbb cccc dddd eeee\nffff \tgggg hhhh", out)
}

func TestWrapAgentTextDoesNotEndALineWithAMarkerLookalike(t *testing.T) {
	// A soft break after a literal "⏎" would read as a split to be joined.
	out, wrapped := wrapAgentText("press the key marked ⏎ to accept the change", 25)
	assert.True(t, wrapped)
	assert.Equal(t, "press the key marked\n⏎ to accept the change", out)

	// The quote prefix counts: "> ⏎" alone would read as a split too.
	out, wrapped = wrapAgentText("> ⏎ "+strings.Repeat("a", 40), 30)
	assert.True(t, wrapped)
	assert.Equal(t, "> ⏎ "+strings.Repeat("a", 20)+" ⏎\n"+strings.Repeat("a", 20), out)
}

func TestWrapAgentTextNeverSplitsInsideACharacter(t *testing.T) {
	in := strings.Repeat("日本語", 20)

	out, wrapped := wrapAgentText(in, 30)

	require.True(t, wrapped)
	for line := range strings.SplitSeq(out, "\n") {
		assert.LessOrEqual(t, len(line), 30)
		assert.True(t, utf8.ValidString(line), "line %q", line)
	}
	assert.Equal(t, in, strings.ReplaceAll(out, " ⏎\n", ""))
}

func TestWrapAgentTextNeverSplitsAnEmojiSequence(t *testing.T) {
	// Three code points joined into one drawn character of 11 bytes.
	const coder = "\U0001F469\u200d\U0001F4BB"
	in := strings.Repeat(coder, 6)

	out, wrapped := wrapAgentText(in, 30)

	require.True(t, wrapped)
	piece := strings.Repeat(coder, 2)
	assert.Equal(t, piece+" ⏎\n"+piece+" ⏎\n"+piece, out)
}

func TestWrapAgentTextAddsNoMarkdownBreaks(t *testing.T) {
	// A line ending in a backslash or a space is a Markdown hard break (or one
	// half of it), so a soft wrap must not leave either at the end of a line.
	out, wrapped := wrapAgentText(`alpha beta gamma delta C:\dir\ next words here`, 30)
	assert.True(t, wrapped)
	assert.Equal(t, "alpha beta gamma delta\nC:\\dir\\ next words here", out)

	// Only a single space is a break point: a run of spaces can matter in a
	// code span, and dropping part of it would change the text.
	out, wrapped = wrapAgentText("alpha beta gamma delta  epsilon zeta", 25)
	assert.True(t, wrapped)
	assert.Equal(t, "alpha beta gamma\ndelta  epsilon zeta", out)
}

func TestWrapAgentTextLeavesShortTextAlone(t *testing.T) {
	in := "short line\n\n```\ncode\n```"

	out, wrapped := wrapAgentText(in, 30)

	assert.False(t, wrapped)
	assert.Equal(t, in, out)

	long := strings.Repeat("word ", 40)
	out, wrapped = wrapAgentText(long, 0)
	assert.False(t, wrapped)
	assert.Equal(t, long, out)
}
