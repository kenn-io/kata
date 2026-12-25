package cli

import (
	"bytes"
	"slices"
	"strings"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"go.kenn.io/kit/textcut"
)

// agentWrapMarker ends each piece of a line split where no space break is
// safe. Removing the " ⏎\n" Kata added restores the original line; a line
// whose own text ends in " ⏎" is left as it is.
const agentWrapMarker = " ⏎"

// agentWrapMinRoom is the least room left after a line's Markdown prefix for
// a soft wrap; deeper nesting gets hard splits instead.
const agentWrapMinRoom = 20

var agentWrapMarkdown = goldmark.New(goldmark.WithExtensions(extension.Table))

// wrapAgentText fits every line of a Markdown body into width bytes for agent
// harnesses that cut long lines. Paragraph lines, including those inside list
// items and blockquotes, wrap at spaces, so the text renders the same. Every
// other line (code, table rows, headings, HTML, link definitions) is split
// with agentWrapMarker. When the wrapped text would render differently after
// all, every long line is split with the marker instead. It reports whether
// anything changed.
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
	// The check pass writes only the soft breaks, leaving every split out, so
	// the text it renders differs from s at the soft breaks alone.
	if soft, softened := fitAgentLines(lines, prose, width, false); softened {
		before, okBefore := renderedText(s)
		after, okAfter := renderedText(soft)
		if !okBefore || !okAfter || before != after {
			prose = nil
		}
	}
	out, _ := fitAgentLines(lines, prose, width, true)
	return out, true
}

// fitAgentLines writes lines, soft-wrapping each one longer than width whose
// content offset prose holds. When split is set, other long lines, words too
// long to wrap and lines whose prefix leaves too little room are split with
// agentWrapMarker; otherwise they are written whole. It reports whether any
// line was soft-wrapped.
func fitAgentLines(lines []string, prose map[int]int, width int, split bool) (string, bool) {
	var b strings.Builder
	softened := false
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		switch start, ok := prose[i]; {
		case len(line) <= width:
			b.WriteString(line)
		case ok:
			softWrapLine(&b, line[:start], line[start:], width, split)
			softened = true
		case split:
			hardSplitLine(&b, line, width)
		default:
			b.WriteString(line)
		}
	}
	return b.String(), softened
}

// renderedText is s rendered to HTML with line endings read as spaces, which
// is how a soft line break inside a paragraph reads. It reports false when s
// cannot be rendered.
func renderedText(s string) (string, bool) {
	var html bytes.Buffer
	if err := agentWrapMarkdown.Convert([]byte(s), &html); err != nil {
		return "", false
	}
	return strings.ReplaceAll(html.String(), "\n", " "), true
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
// left, or a whole line whose prefix leaves too little room, is split with
// the marker when split is set and written whole otherwise, with the same
// break positions either way.
func softWrapLine(b *strings.Builder, prefix, rest string, width int, split bool) {
	cont := []byte(prefix)
	for i, c := range cont {
		if c != '>' && c != ' ' && c != '\t' {
			cont[i] = ' '
		}
	}
	if width-len(prefix) < agentWrapMinRoom || width-len(cont) < agentWrapMinRoom {
		if split {
			hardSplitLine(b, prefix+rest, width)
		} else {
			b.WriteString(prefix + rest)
		}
		return
	}
	cur := prefix
	for len(cur)+len(rest) > width {
		room := width - len(cur)
		if at := softBreak(cur, rest, room); at > 0 {
			b.WriteString(cur)
			b.WriteString(rest[:at])
			b.WriteByte('\n')
			rest = rest[at+1:]
			cur = string(cont)
			continue
		}
		n := runeFloor(rest, room-len(agentWrapMarker))
		b.WriteString(cur)
		b.WriteString(rest[:n])
		if split {
			b.WriteString(agentWrapMarker)
			b.WriteByte('\n')
		}
		rest = rest[n:]
		cur = ""
	}
	b.WriteString(cur)
	b.WriteString(rest)
}

// softBreak returns the index of the last single space within room where the
// line cur+rest[:i] may end without changing how the paragraph renders: the
// space has no space or tab beside it (a continuation line loses its leading
// tab, and a run of spaces can be meaningful in a code span), the line does
// not end in a backslash (a Markdown hard break) or in what reads as
// agentWrapMarker, a line's own trailing " ⏎" is not moved off it, and the
// next line cannot start a new block. It returns 0
// when there is no such space.
func softBreak(cur, rest string, room int) int {
	for i := min(room, len(rest)-2); i > 0; i-- {
		if rest[i] != ' ' || isSpaceOrTab(rest[i-1]) || isSpaceOrTab(rest[i+1]) || rest[i-1] == '\\' {
			continue
		}
		// Keep a line's own trailing " ⏎" on it, and never end a line in one.
		if rest[i:] == agentWrapMarker || strings.HasSuffix(rest[:i], agentWrapMarker) ||
			i < len(agentWrapMarker) && strings.HasSuffix(cur+rest[:i], agentWrapMarker) {
			continue
		}
		if !startsMarkdownBlock(rest[i+1:]) {
			return i
		}
	}
	return 0
}

func isSpaceOrTab(c byte) bool { return c == ' ' || c == '\t' }

// startsMarkdownBlock reports whether a line beginning with s could end the
// paragraph above it: a list item, quote, heading, fence, HTML block, table
// row, thematic break or setext underline. It errs towards true; a line that
// is refused here is only wrapped elsewhere or split.
func startsMarkdownBlock(s string) bool {
	if strings.ContainsRune("-+*>#=<|~`_", rune(s[0])) {
		return true
	}
	digits := len(s) - len(strings.TrimLeft(s, "0123456789"))
	return digits > 0 && digits < len(s) && (s[digits] == '.' || s[digits] == ')')
}

// hardSplitLine writes line in pieces of at most width bytes, marker included,
// without splitting a character.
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
	if n := len(textcut.PrefixBytes(s, limit)); n > 0 {
		return n
	}
	chars := graphemes.FromString(s)
	chars.Next()
	return chars.End()
}
