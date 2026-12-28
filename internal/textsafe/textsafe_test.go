package textsafe

import (
	"strings"
	"testing"
)

// TestBlock covers the multi-line sanitizer. Each case names the threat
// or property under test; exact-string equality implicitly proves the
// dangerous bytes were stripped.
func TestBlock(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// CSI escape (ESC [ 2 J) would blank the user's terminal.
		{"strips_ansi_csi", "before\x1b[2Jafter", "beforeafter"},
		// OSC family — title sets and OSC-8 hyperlinks can render as
		// legitimate-looking text linking to an attacker URL.
		{"strips_ansi_osc", "click \x1b]8;;https://evil.example/\x1b\\here\x1b]8;;\x1b\\!", "click here!"},
		// U+202E RIGHT-TO-LEFT OVERRIDE visually inverts subsequent
		// text; Cf runes are stripped alongside C0/C1 controls.
		{"strips_bidi_override", "safe\u202eevil", "safeevil"},
		// Block is for multi-line contexts, so legitimate body content
		// with newlines and tabs survives.
		{"preserves_newlines_and_tabs", "line one\nline two\tindented", "line one\nline two\tindented"},
		{"empty_string", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Block(tc.in); got != tc.want {
				t.Fatalf("Block(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestLine covers the single-line sanitizer, which stacks on Block and
// additionally collapses newlines/tabs that would break row layout.
func TestLine(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// Embedded newlines become the literal `\n` so the row stays
		// one visual line.
		{"replaces_newline_with_literal_escape", "title with\nembedded newline", `title with\nembedded newline`},
		// Tabs render at variable widths across terminals and break
		// column alignment; replace with a single space.
		{"replaces_tabs_with_space", "title\twith\ttabs", "title with tabs"},
		// Line inherits ANSI stripping from Block.
		{"strips_ansi", "title\x1b[31mred\x1b[0mback", "titleredback"},
		// \r in a single-row context can rewind the cursor and
		// overwrite the rest of the row.
		{"strips_carriage_return", "good\rbad", "goodbad"},
		{"empty_string", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Line(tc.in); got != tc.want {
				t.Fatalf("Line(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestProse covers the zero-width joiners. They stay only where they change
// how the text reads, so they cannot hide in text that looks the same without.
func TestProse(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"keeps_persian_non_joiner", "می\u200cشود", "می\u200cشود"},
		{"keeps_non_joiner_after_vowel_mark", "نَ\u200cشد", "نَ\u200cشد"},
		{"keeps_joiner_after_virama", "क्\u200dष क्\u200cष", "क्\u200dष क्\u200cष"},
		{"keeps_joiner_before_virama", "র\u200d্যাব", "র\u200d্যাব"},
		{"keeps_joined_emoji", "👨🏽\u200d💻 🏳️\u200d🌈 ❤️\u200d🔥 👁️\u200d🗨️", "👨🏽\u200d💻 🏳️\u200d🌈 ❤️\u200d🔥 👁️\u200d🗨️"},
		{"drops_between_latin_letters", "ad\u200cmin ad\u200dmin", "admin admin"},
		{"drops_joiner_between_arabic_letters", "می\u200dشود", "میشود"},
		{"drops_between_indic_letters_without_virama", "क\u200dम", "कम"},
		{"drops_next_to_virama_between_latin_letters", "a\u094d\u200db a\u200c\u094db", "a\u094db a\u094db"},
		{"drops_after_virama_before_latin_letter", "क्\u200da", "क्a"},
		{"drops_between_emoji_and_letter", "👨\u200da a\u200d👨", "👨a a👨"},
		{"drops_non_joiner_between_emoji", "👨\u200c💻", "👨💻"},
		{"drops_at_start_and_end", "\u200cمی\u200c", "می"},
		{"drops_at_word_edges", "می\u200c شود", "می شود"},
		{"collapses_runs", "می\u200c\u200d\u200c\u200cشود", "می\u200cشود"},
		{"drops_next_to_removed_characters", "می\u200c\u202eشود", "میشود"},
		{"still_strips_the_rest", "a\x1b[2Jb\u202ec\u200bd\u2066e\u009bf", "abcdef"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Prose(tc.in)
			if got != tc.want {
				t.Fatalf("Prose(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := Prose(got); again != got {
				t.Fatalf("Prose is not stable: %q became %q", got, again)
			}
		})
	}
	// Names go through Block and Line, which never keep a joiner.
	for _, name := range []string{"می\u200cشود", "क्\u200dष", "👨\u200d💻"} {
		if got := Line(name); strings.ContainsAny(got, "\u200c\u200d") {
			t.Fatalf("Line(%q) = %q, want no joiner", name, got)
		}
	}
}
