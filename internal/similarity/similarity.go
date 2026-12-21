// Package similarity provides text-normalization primitives used by both the
// idempotency fingerprint (Canonical only) and the look-alike soft-block
// pipeline (full Tokenize → Jaccard → Score). All functions are pure; no DB,
// no I/O, no goroutines.
package similarity

import (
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

// SameTitle reports whether the first 500 code points of both titles match
// after NFC normalization, whitespace collapsing, lowercasing, and trimming
// trailing sentence punctuation (., !, ?). Word order, repeats, stop words,
// endings, and inner symbols (such as 1.2.1, 2026-11-12, and C++) are
// preserved so distinct titles never collide. A single ASCII word (such as
// "Cleanup") or one repeated word never matches on title alone; an unspaced
// multi-character non-ASCII title (such as a CJK sentence) does.
func SameTitle(a, b string) bool {
	normA := normalizeTitle(a)
	if normA == "" || normA != normalizeTitle(b) {
		return false
	}
	distinct := tokenSet(Tokenize(TitlePrefix(a)))
	if len(distinct) >= 2 {
		return true
	}
	return len(distinct) == 1 && !isASCII(normA) && utf8.RuneCountInString(normA) >= 4
}

func normalizeTitle(s string) string {
	return strings.TrimRight(strings.ToLower(Canonical(TitlePrefix(s))), ".!? ")
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func isSingleASCIIWord(tokens []string) bool {
	return len(tokens) == 1 && isASCII(tokens[0])
}

func titleScoreWords(title string) []string {
	canon := strings.ToLower(Canonical(TitlePrefix(title)))
	if canon == "" {
		return nil
	}
	var words []string
	for raw := range strings.FieldsSeq(canon) {
		if w := strings.Trim(raw, ".,!?:;()[]{}\"'`"); w != "" {
			words = append(words, w)
		}
	}
	return words
}

func lcsLen(a, b []string) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for _, wa := range a {
		for j, wb := range b {
			if wa == wb {
				curr[j+1] = prev[j] + 1
			} else {
				curr[j+1] = max(prev[j+1], curr[j])
			}
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// TitleScore returns the order-preserving word overlap (LCS / (|A| + |B| - LCS))
// over the first 500 code points of both titles, keeping case-folded unstemmed
// words, stop words, repeats, and inner symbols intact. A title with no words
// scores 1 against identical title text and 0 otherwise.
func TitleScore(a, b string) float64 {
	wordsA, wordsB := titleScoreWords(a), titleScoreWords(b)
	if len(wordsA) == 0 || len(wordsB) == 0 {
		if len(wordsA) == 0 && a == b {
			return 1
		}
		return 0
	}
	common := lcsLen(wordsA, wordsB)
	return float64(common) / float64(len(wordsA)+len(wordsB)-common)
}

// Score returns the weighted similarity between two issues:
//
//	0.6 * Jaccard(title[:500] tokens) + 0.4 * Jaccard(body[:500] tokens)
//
// Field slicing is rune-based: the first 500 Unicode codepoints of each title
// and body are tokenized. Spec §3.7. When either bounded body has no tokens,
// byte-identical full titles score 1 unless the title is a single ASCII word
// (such as "Cleanup"), which needs body overlap to reach the threshold.
func Score(titleA, bodyA, titleB, bodyB string) float64 {
	titleTokensA := Tokenize(TitlePrefix(titleA))
	bodyTokensA, bodyTokensB := Tokenize(BodyPrefix(bodyA)), Tokenize(BodyPrefix(bodyB))
	if titleA == titleB && (len(bodyTokensA) == 0 || len(bodyTokensB) == 0) && !isSingleASCIIWord(titleTokensA) {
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
