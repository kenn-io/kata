package main

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

// agentWrapMarker ends each piece of a line split where no space break is
// safe. Removing every " ⏎\n" restores the original line.
const agentWrapMarker = " ⏎"

// agentWrapMinRoom is the least room left after a line's Markdown prefix for
// a soft wrap; deeper nesting gets hard splits instead.
const agentWrapMinRoom = 20

var agentWrapMarkdown = goldmark.New(goldmark.WithExtensions(extension.Table))

// wrapAgentText fits every line of a Markdown body into width bytes for agent
// harnesses that cut long lines. Paragraph lines, including those inside list
// items and blockquotes, wrap at spaces, so the text renders the same. Every
// other line (code, table rows, headings, HTML, link definitions) is split
// with agentWrapMarker. It reports whether anything changed.
func wrapAgentText(s string, width int) (string, bool) {
	if width <= 0 || len(s) <= width && !strings.Contains(s, "\n") {
		return s, false
	}
	lines := strings.Split(s, "\n")
	if !slices.ContainsFunc(lines, func(line string) bool { return len(line) > width }) {
		return s, false
	}
	starts := make([]int, len(lines))
	for i, offset := 1, 0; i < len(lines); i++ {
		offset += len(lines[i-1]) + 1
		starts[i] = offset
	}
	prose := paragraphContentStarts(s, starts)
	var b strings.Builder
	b.Grow(len(s) + len(s)/width*(len(agentWrapMarker)+1))
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch start, ok := prose[i]; {
		case len(line) <= width:
			b.WriteString(line)
		case ok:
			softWrapLine(&b, line[:start], line[start:], width)
		default:
			hardSplitLine(&b, line, width)
		}
	}
	return b.String(), true
}

// paragraphContentStarts maps each line that belongs to a paragraph to the
// offset where its text starts after list, quote and indentation prefixes.
func paragraphContentStarts(s string, starts []int) map[int]int {
	src := []byte(s)
	doc := agentWrapMarkdown.Parser().Parse(text.NewReader(src))
	prose := map[int]int{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || (n.Kind() != ast.KindParagraph && n.Kind() != ast.KindTextBlock) {
			return ast.WalkContinue, nil
		}
		segments := n.Lines()
		for i := range segments.Len() {
			start := segments.At(i).Start
			line, _ := slices.BinarySearch(starts, start)
			if line == len(starts) || starts[line] != start {
				line--
			}
			if _, seen := prose[line]; !seen {
				prose[line] = start - starts[line]
			}
		}
		return ast.WalkSkipChildren, nil
	})
	return prose
}

// softWrapLine breaks text at spaces, starting with prefix and continuing
// with the same prefix minus its list markers. A word wider than the room
// left is split with the marker.
func softWrapLine(b *strings.Builder, prefix, rest string, width int) {
	cont := []byte(prefix)
	for i, c := range cont {
		if c != '>' && c != ' ' && c != '\t' {
			cont[i] = ' '
		}
	}
	if width-len(prefix) < agentWrapMinRoom || width-len(cont) < agentWrapMinRoom {
		hardSplitLine(b, prefix+rest, width)
		return
	}
	cur := prefix
	for len(cur)+len(rest) > width {
		room := width - len(cur)
		if at := softBreak(rest, room); at > 0 {
			b.WriteString(cur)
			b.WriteString(rest[:at])
			b.WriteByte('\n')
			rest = strings.TrimLeft(rest[at:], " ")
			cur = string(cont)
			continue
		}
		n := runeFloor(rest, room-len(agentWrapMarker))
		b.WriteString(cur)
		b.WriteString(rest[:n])
		b.WriteString(agentWrapMarker)
		b.WriteByte('\n')
		rest = rest[n:]
		cur = ""
	}
	b.WriteString(cur)
	b.WriteString(rest)
}

// softBreak returns the last space within room where a line may end: one that
// follows neither a space nor a backslash (either would make a Markdown hard
// break) and has text after it. It returns 0 when there is none.
func softBreak(rest string, room int) int {
	for i := min(room, len(rest)-1); i > 0; i-- {
		if rest[i] == ' ' && rest[i-1] != ' ' && rest[i-1] != '\\' && strings.TrimLeft(rest[i:], " ") != "" {
			return i
		}
	}
	return 0
}

// hardSplitLine writes line in pieces of at most width bytes, marker included,
// without splitting a UTF-8 character.
func hardSplitLine(b *strings.Builder, line string, width int) {
	for len(line) > width {
		n := runeFloor(line, width-len(agentWrapMarker))
		b.WriteString(line[:n])
		b.WriteString(agentWrapMarker)
		b.WriteByte('\n')
		line = line[n:]
	}
	b.WriteString(line)
}

// runeFloor returns the largest n <= limit that ends on a character boundary
// of s, and at least one whole character so splitting always progresses.
func runeFloor(s string, limit int) int {
	if limit >= len(s) {
		return len(s)
	}
	for n := limit; n > 0; n-- {
		if utf8.RuneStart(s[n]) {
			return n
		}
	}
	_, size := utf8.DecodeRuneInString(s)
	return size
}
