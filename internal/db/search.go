package db

import (
	"strings"
	"unicode/utf8"
)

// Keep the index's match boundaries until after whitespace normalization.
// A native window of 16 tokens can exceed 160 characters before the first hit.
const (
	SearchMatchStart = "\x01+\x02"
	SearchMatchEnd   = "\x01-\x02"
)

// SearchCommentExcerpt removes the native match markers and keeps the first
// matched term in view even when the surrounding tokens are very long.
func SearchCommentExcerpt(snippet string) string {
	const limit = 160
	snippet = strings.Join(strings.Fields(snippet), " ")
	before, rest, marked := strings.Cut(snippet, SearchMatchStart)
	term, _, _ := strings.Cut(rest, SearchMatchEnd)
	plain := strings.ReplaceAll(strings.ReplaceAll(snippet, SearchMatchStart, ""), SearchMatchEnd, "")
	runes := []rune(plain)
	if len(runes) <= limit {
		return plain
	}
	if !marked {
		return strings.TrimSpace(string(runes[:limit]))
	}
	context := max(0, limit-utf8.RuneCountInString(term))
	start := min(len(runes)-limit, max(0, utf8.RuneCountInString(before)-context/2))
	return strings.TrimSpace(string(runes[start : start+limit]))
}
