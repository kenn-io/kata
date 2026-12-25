// Package searchexcerpt selects matching passages from issue bodies and comments.
package searchexcerpt

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/textcut"
	"golang.org/x/text/unicode/norm"
)

const agentSearchExcerptLimit = 160

type searchExcerptToken struct {
	raw, value       string
	word, runeOffset int
	runeLength       int
}

// Excerpt centers a short passage on the first matching query word, falling back to the beginning.
func Excerpt(query, body string) string {
	words := strings.Fields(body)
	if len(words) == 0 {
		return ""
	}
	hit, focusStart, matchLength := firstMatch(query, words)
	found := focusStart >= 0
	start := 0
	if found {
		start = max(0, hit-8)
	}
	end := min(len(words), start+24)
	excerptRunes := []rune(strings.Join(words[start:end], " "))
	for _, word := range words[:start] {
		focusStart -= utf8.RuneCountInString(word) + 1
	}
	leftTrimmed := start > 0
	rightTrimmed := end < len(words)
	markerRunes := 0
	if leftTrimmed {
		markerRunes += 2
	}
	if rightTrimmed {
		markerRunes += 2
	}
	if len(excerptRunes)+markerRunes <= agentSearchExcerptLimit {
		return formatSearchExcerpt(excerptRunes, leftTrimmed, rightTrimmed)
	}

	// Reserve room for both ellipsis markers. Center the bounded window on
	// the matched query term so long context before it cannot hide the match.
	windowSize := agentSearchExcerptLimit - 4
	windowStart := 0
	if focusStart >= 0 {
		focusEnd := focusStart + matchLength
		windowStart = max(0, (focusStart+focusEnd-windowSize)/2)
		windowStart = min(windowStart, max(0, len(excerptRunes)-windowSize))
	}
	text := string(excerptRunes)
	// Start at the first whole character at or after windowStart.
	head, skipped := 0, 0
	for chars := graphemes.FromString(text); skipped < windowStart && chars.Next(); head = chars.End() {
		skipped += utf8.RuneCountInString(chars.Value())
	}
	window := textcut.PrefixRunes(text[head:], windowSize)
	return formatSearchExcerpt(
		[]rune(window),
		leftTrimmed || head > 0,
		rightTrimmed || head+len(window) < len(text),
	)
}

func firstMatch(query string, words []string) (int, int, int) {
	var phrases [][]searchExcerptToken
	queryWords, _ := SearchWords(query, false)
	for _, word := range queryWords {
		if tokens := tokenizeSearchExcerpt(word); len(tokens) > 0 {
			phrases = append(phrases, tokens)
		}
	}
	var tokens []searchExcerptToken
	offset := 0
	for i, word := range words {
		for _, token := range tokenizeSearchExcerpt(word) {
			token.word = i
			token.runeOffset += offset
			tokens = append(tokens, token)
		}
		offset += utf8.RuneCountInString(word) + 1
	}
	for i, token := range tokens {
		for _, phrase := range phrases {
			if start, end, ok := matchPhrase(tokens[i:], phrase); ok {
				return token.word, start, end - start
			}
		}
	}
	return 0, -1, 0
}

func matchPhrase(tokens, phrase []searchExcerptToken) (int, int, bool) {
	if len(tokens) < len(phrase) {
		return 0, 0, false
	}
	start, end := tokens[0].runeOffset, 0
	for i, term := range phrase {
		token := tokens[i]
		end = token.runeOffset + token.runeLength
		if token.value == term.value {
			continue
		}
		if !lexical.ContainsUnspaced(term.value) {
			return 0, 0, false
		}
		raw := strings.ToLower(token.raw)
		at := strings.Index(raw, strings.ToLower(term.raw))
		if at < 0 {
			return 0, 0, false
		}
		offset := token.runeOffset + utf8.RuneCountInString(raw[:at])
		if i == 0 {
			start = offset
		}
		end = offset + term.runeLength
	}
	return start, end, true
}

func tokenizeSearchExcerpt(value string) []searchExcerptToken {
	runes := []rune(value)
	tokens := make([]searchExcerptToken, 0, len(strings.Fields(value)))
	for i := 0; i < len(runes); {
		if !isSearchExcerptTokenRune(runes[i]) {
			i++
			continue
		}
		start := i
		for i < len(runes) && isSearchExcerptTokenRune(runes[i]) {
			i++
		}
		raw := string(runes[start:i])
		tokens = append(tokens, searchExcerptToken{
			raw:        raw,
			value:      foldSearchExcerptToken(raw),
			runeOffset: start,
			runeLength: i - start,
		})
	}
	return tokens
}

// foldSearchExcerptToken lowercases and strips combining marks so excerpt
// matching folds diacritics the way both lexical search backends do.
func foldSearchExcerptToken(value string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(value) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func isSearchExcerptTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func formatSearchExcerpt(runes []rune, leftTrimmed, rightTrimmed bool) string {
	excerpt := string(runes)
	if leftTrimmed {
		excerpt = "… " + excerpt
	}
	if rightTrimmed {
		excerpt += " …"
	}
	return excerpt
}
