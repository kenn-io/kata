// Package textsafe sanitizes user-authored text before it is rendered
// to a terminal. The CLI and TUI both consume agent-generated content
// (issue titles, bodies, comments, author / owner fields, label names)
// from the daemon. Without sanitization, a malicious or accidental
// title containing ANSI escape sequences could clear the screen, set
// the window title, hyperlink to an attacker-controlled URL, or paint
// over surrounding rows. Embedded control characters (carriage
// returns, vertical tabs, bidi overrides) can similarly reorder or
// hide content.
//
// JSON output paths must NOT use this package — agents and downstream
// tools need the daemon's raw bytes. Sanitization belongs at the
// human-facing terminal boundary only.
package textsafe

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/lazyre"
)

// ansiEscapePattern matches the two ANSI escape families an agent-
// authored string could realistically reach a terminal with:
//
//   - CSI: ESC [ ... <final byte> — colors, cursor moves, scroll regions.
//   - OSC: ESC ] ... (BEL | ESC \) — title sets, hyperlinks, palette.
//
// Other escape families (DCS, SOS, PM, APC) are rare in practice and
// the OSC alternation here would not catch them, but the IsControl-
// strip below removes their introducer (ESC) so they cannot
// initiate. Stripping the introducer alone leaves the payload as
// plain text in the buffer, which is the conservative outcome.
var ansiEscapePattern = lazyre.New(
	`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\]([^\x07\x1b]|\x1b[^\\])*(\x07|\x1b\\)`,
)

// StripANSI removes only the ANSI escape sequences from s, leaving
// every other rune (including newlines, tabs, and Unicode control
// characters) intact. Use for width-measurement helpers that need
// to count visible cells in already-styled output — sanitization
// (Block / Line) would mangle the content. Not for input rendering.
func StripANSI(s string) string {
	if strings.IndexByte(s, '\x1b') < 0 {
		return s
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

// Block sanitizes s for multi-line terminal output. Strips ANSI
// escape sequences and Unicode control characters so agent-authored
// text cannot push the terminal into an arbitrary state. Newlines
// and tabs survive because issue bodies and comments legitimately
// contain them; every other control rune is dropped.
//
// Cf (Unicode "Format" category) is dropped explicitly because
// unicode.IsControl returns false for it — but Cf includes runes
// like U+202E RIGHT-TO-LEFT OVERRIDE that can spoof or visually
// reorder agent-authored text in the TUI even after ANSI/control
// stripping. Treat them as untrusted alongside the C0/C1 controls.
//
// Apply at every render-time boundary that touches user-supplied
// text destined for the human-facing terminal: titles, bodies,
// comment bodies, authors, owners, event payloads. Daemon-generated
// structural tokens (status keywords, timestamps, issue numbers)
// are trusted and don't need this.
func Block(s string) string { return strip(s, false) }

// Prose is Block for titles, bodies, comments and messages. It also keeps
// U+200C and U+200D where they change how the text reads: Persian and Indic
// words are misspelled and joined emoji fall apart without them. Everywhere
// else they are invisible, so they are dropped.
//
// Refs, project names, actors and labels must use Block or Line: between some
// Arabic letters a joiner shows nothing, so two names could look the same.
func Prose(s string) string { return strip(s, true) }

func strip(s string, keepJoiners bool) string {
	if s == "" {
		return s
	}
	if strings.IndexByte(s, '\x1b') >= 0 {
		s = ansiEscapePattern.ReplaceAllString(s, "")
	}
	if !strings.ContainsFunc(s, IsUnsafeTerminalRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	// prev is the last rune kept; base is the last one that is not a mark or
	// a skin tone on another.
	var prev, base rune
	for i, r := range s {
		if IsUnsafeTerminalRune(r) {
			if !keepJoiners || r != zwnj && r != zwj {
				continue
			}
			next, _ := utf8.DecodeRuneInString(s[i+utf8.RuneLen(r):])
			if !joinerShows(r, base, prev, next) {
				continue
			}
		}
		b.WriteRune(r)
		prev = r
		if !unicode.IsMark(r) && (r < 0x1F3FB || r > 0x1F3FF) {
			base = r
		}
	}
	return b.String()
}

const (
	zwnj = '\u200c'
	zwj  = '\u200d'
	// viramas are the Indic signs that join two consonants. A joiner next to
	// one picks the shape of the joined letters.
	viramas = "\u094d\u09cd\u0a4d\u0acd\u0b4d\u0bcd\u0c4d\u0ccd\u0d4d\u0dca"
)

// joinerShows reports whether joiner has a visible purpose between the text
// ending in prev, whose last base character is base, and next.
func joinerShows(joiner, base, prev, next rune) bool {
	switch {
	case isIndicLetter(base) && strings.ContainsRune(viramas, prev):
		return isIndicLetter(next)
	case isIndicLetter(base) && strings.ContainsRune(viramas, next):
		return true
	case joiner == zwnj:
		return unicode.IsLetter(base) && unicode.Is(unicode.Arabic, base) &&
			unicode.IsLetter(next) && unicode.Is(unicode.Arabic, next)
	default:
		return isEmoji(base) && isEmoji(next)
	}
}

// isIndicLetter covers the blocks of the viramas, Devanagari to Sinhala.
func isIndicLetter(r rune) bool {
	return r >= 0x0900 && r <= 0x0DFF && unicode.IsLetter(r)
}

// isEmoji covers the characters used in joined emoji.
func isEmoji(r rune) bool {
	return r >= 0x1F000 && unicode.Is(unicode.So, r) ||
		r >= 0x2600 && r <= 0x27BF || r == 0x2194 || r == 0x2195 || r == 0x2B1B
}

// Line sanitizes s for single-line terminal output. Same control /
// ANSI stripping as Block, plus replaces every embedded newline with
// the literal escape sequence "\n" so the rendered output stays on
// a single visual row. Use for list rows, owner / author cells, and
// any other context where a newline in the source would break the
// caller's row layout.
//
// Tabs are replaced with a single space (most terminals render tabs
// at variable widths that would break column alignment) and carriage
// returns are dropped (\r in a single-row context can rewind the
// cursor and overwrite the rest of the row).
func Line(s string) string { return oneLine(Block(s)) }

// ProseLine is Line for titles and messages. See Prose.
func ProseLine(s string) string { return oneLine(Prose(s)) }

func oneLine(s string) string {
	if !strings.ContainsAny(s, "\n\t") {
		return s
	}
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\t", " ")
	return s
}

// IsUnsafeTerminalRune reports whether r is a control character or
// invisible Unicode format rune that should be stripped. Newline
// and tab survive (the caller decides per-context — Line replaces
// them, Block keeps them); everything else is removed.
func IsUnsafeTerminalRune(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}
