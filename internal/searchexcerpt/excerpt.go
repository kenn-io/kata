// Package searchexcerpt selects matching passages from issue bodies and comments.
package searchexcerpt

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/lexical"
	"golang.org/x/text/unicode/norm"
)

const agentSearchExcerptLimit = 160

type searchExcerptToken struct {
	raw, value string
	runeOffset int
	runeLength int
}

// Excerpt centers a short passage on the first matching token, falling back to the beginning.
func Excerpt(query, body string) string {
	words := strings.Fields(body)
	if len(words) == 0 {
		return ""
	}
	queryTokens := tokenizeSearchExcerpt(query)
	hit := 0
	matchOffset := 0
	matchLength := 0
	found := false
	for i, word := range words {
		for _, candidate := range tokenizeSearchExcerpt(word) {
			for _, queryToken := range queryTokens {
				if lexical.ContainsUnspaced(queryToken.value) {
					raw := strings.ToLower(candidate.raw)
					if at := strings.Index(raw, strings.ToLower(queryToken.raw)); at >= 0 {
						hit = i
						matchOffset = candidate.runeOffset + utf8.RuneCountInString(raw[:at])
						matchLength = queryToken.runeLength
						found = true
						break
					}
				}
				if candidate.value == queryToken.value {
					hit = i
					matchOffset = candidate.runeOffset
					matchLength = candidate.runeLength
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			break
		}
	}
	start := 0
	if found {
		start = max(0, hit-8)
	}
	end := min(len(words), start+24)
	excerptRunes := []rune(strings.Join(words[start:end], " "))
	focusStart := -1
	if found {
		focusStart = matchOffset
		for i := start; i < hit; i++ {
			focusStart += utf8.RuneCountInString(words[i]) + 1
		}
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
	windowEnd := min(len(excerptRunes), windowStart+windowSize)
	return formatSearchExcerpt(
		excerptRunes[windowStart:windowEnd],
		leftTrimmed || windowStart > 0,
		rightTrimmed || windowEnd < len(excerptRunes),
	)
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
