package main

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

func TestWrapAgentTextAddsNoMarkdownBreaks(t *testing.T) {
	// A line ending in a backslash or a space is a Markdown hard break (or one
	// half of it), so a soft wrap must not leave either at the end of a line.
	out, wrapped := wrapAgentText(`alpha beta gamma delta C:\dir\ next words here`, 30)
	assert.True(t, wrapped)
	assert.Equal(t, "alpha beta gamma delta\nC:\\dir\\ next words here", out)

	out, wrapped = wrapAgentText("alpha beta gamma delta  epsilon zeta", 25)
	assert.True(t, wrapped)
	assert.Equal(t, "alpha beta gamma delta\nepsilon zeta", out)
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
