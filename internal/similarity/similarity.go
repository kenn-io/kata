// Package similarity provides text-normalization primitives used by both the
// idempotency fingerprint (Canonical only) and the look-alike soft-block
// pipeline (full Tokenize → Jaccard → Score). All functions are pure; no DB,
// no I/O, no goroutines.
package similarity

import (
	"maps"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Canonical normalizes a string for fingerprinting: NFC, trim leading/trailing
// whitespace, collapse runs of any Unicode whitespace into a single ASCII
// space. Case is preserved — fingerprint is case-sensitive per spec §3.6.
func Canonical(s string) string {
	s = norm.NFC.String(s)
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true // suppresses leading whitespace
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	out := b.String()
	return strings.TrimRight(out, " ")
}

// stopWords is the fixed v1 list. Membership check is O(1) via map.
var stopWords = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {}, "be": {},
	"by": {}, "for": {}, "from": {}, "has": {}, "have": {}, "in": {}, "is": {},
	"it": {}, "of": {}, "on": {}, "or": {}, "that": {}, "the": {}, "this": {},
	"to": {}, "was": {}, "were": {}, "will": {}, "with": {},
}

// Tokenize lowercases s, splits on non-letter-or-digit boundaries, drops
// stop-words and tokens shorter than 2 runes, and applies a simple
// suffix-stripper (ing → "", ed → "", es → "", s → "").
func Tokenize(s string) []string {
	return tokenize(s, false)
}

// TitleWords includes single letters and digits when comparing titles alone.
func TitleWords(title string) []string {
	return tokenize(TitlePrefix(title), true)
}

func tokenize(s string, keepSingles bool) []string {
	s = strings.ToLower(norm.NFC.String(s))
	var out []string
	for word := range strings.FieldsFuncSeq(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if _, stop := stopWords[word]; stop {
			continue
		}
		if keepSingles && utf8.RuneCountInString(word) == 1 {
			out = append(out, word)
		} else if tok := stem(word); utf8.RuneCountInString(tok) >= 2 {
			out = append(out, tok)
		}
	}
	return out
}

// stem strips a small set of English suffixes. Order matters: longer suffixes
// before shorter ones so "testing" → "test" not "testin".
func stem(t string) string {
	for _, suf := range []string{"ing", "ed", "es", "s"} {
		if len(t) > len(suf)+1 && strings.HasSuffix(t, suf) {
			return t[:len(t)-len(suf)]
		}
	}
	return t
}

// Jaccard returns |A ∩ B| / |A ∪ B| treating inputs as sets. Empty inputs
// (either side) return 0 — a deliberate choice so a brand-new issue's empty
// body doesn't inflate similarity against another issue with an empty body.
func Jaccard(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	setA, setB := tokenSet(a), tokenSet(b)
	intersect := 0
	for t := range setA {
		if _, ok := setB[t]; ok {
			intersect++
		}
	}
	union := len(setA) + len(setB) - intersect
	return float64(intersect) / float64(union)
}

func tokenSet(tokens []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		set[t] = struct{}{}
	}
	return set
}

const (
	titleWeight = 0.6
	bodyWeight  = 0.4
	// Threshold is the duplicate warning threshold from spec §3.7.
	Threshold = 0.7
	// MinTitleJaccard assumes the maximum possible body overlap of 1.
	MinTitleJaccard = (Threshold - bodyWeight) / titleWeight
)

// SameTitle reports whether the first 500 code points of both titles hold the
// same set of two or more tokens. Tokenize lowercases and drops punctuation
// and stop words, so case, punctuation and word order do not matter. A title
// with fewer than two distinct tokens never matches this way: one word alone
// is too weak a signal. Tokenize also drops one-character words, which leaves
// "migrate table 1" and "migrate table 2" with equal token sets, so those
// words, the stop word "a" aside, must be the same in both titles too.
func SameTitle(a, b string) bool {
	words := tokenSet(TitleWords(a))
	long := 0
	for word := range words {
		if utf8.RuneCountInString(word) >= 2 {
			long++
		}
	}
	return long >= 2 && maps.Equal(words, tokenSet(TitleWords(b)))
}

// TitleScore returns the Jaccard overlap of the words in the first 500 code
// points of both titles: their tokens plus the one-character words SameTitle
// compares, so "migrate table 1" and "migrate table 2" overlap in two words
// of four. A title with no words scores 1 against identical title text and 0
// otherwise.
func TitleScore(a, b string) float64 {
	wordsA := TitleWords(a)
	if len(wordsA) == 0 && a == b {
		return 1
	}
	return Jaccard(wordsA, TitleWords(b))
}

// Score returns the weighted similarity between two issues:
//
//	0.6 * Jaccard(title[:500] tokens) + 0.4 * Jaccard(body[:500] tokens)
//
// Field slicing is rune-based: the first 500 Unicode codepoints of each title
// and body are tokenized. Spec §3.7. A title without tokens (punctuation,
// emoji, one rune, stop words only) cannot overlap anything, so identical
// full title strings of that kind score 1 when either bounded body has no
// tokens. A title with tokens gets no such shortcut: identical one-token
// titles score 0.6 without body overlap.
func Score(titleA, bodyA, titleB, bodyB string) float64 {
	titleTokensA := Tokenize(TitlePrefix(titleA))
	bodyTokensA, bodyTokensB := Tokenize(BodyPrefix(bodyA)), Tokenize(BodyPrefix(bodyB))
	if len(titleTokensA) == 0 && titleA == titleB && (len(bodyTokensA) == 0 || len(bodyTokensB) == 0) {
		return 1
	}
	titleScore := Jaccard(titleTokensA, Tokenize(TitlePrefix(titleB)))
	bodyScore := Jaccard(bodyTokensA, bodyTokensB)
	return titleWeight*titleScore + bodyWeight*bodyScore
}

const lookalikePrefixRunes = 500

// RunePrefix returns at most the first limit Unicode code points of value.
func RunePrefix(value string, limit int) string {
	count := 0
	for i := range value {
		if count == limit {
			return value[:i]
		}
		count++
	}
	return value
}

// BodyPrefix returns the first 500 runes of body. If body has fewer than 500
// runes, it is returned unchanged.
func BodyPrefix(body string) string {
	return RunePrefix(body, lookalikePrefixRunes)
}

// TitlePrefix returns the first 500 runes of title. If title has fewer than
// 500 runes, it is returned unchanged.
func TitlePrefix(title string) string {
	return RunePrefix(title, lookalikePrefixRunes)
}

// LookalikeQuery returns the issue text used to retrieve look-alike
// candidates. Its title and body portions match the prefixes used by Score.
func LookalikeQuery(title, body string) string {
	return strings.TrimSpace(TitlePrefix(title) + " " + BodyPrefix(body))
}
