package db

import (
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
)

// SearchWords splits query terms and optionally separates words that match inside unspaced text.
// Keep punctuation within identifiers such as C#中, .NET版, and 1,000元.
func SearchWords(query string, matchUnspaced bool) (ordinary, unspaced []string) {
	scripts := lexical.EnableCharacterPhrase()
	for field := range strings.FieldsSeq(query) {
		for _, word := range splitSearchField(field) {
			if matchUnspaced && (scripts.IndexFor(word) == lexical.IndexCJK || strings.ContainsFunc(word, isSoutheastAsianLetter)) {
				word = strings.TrimLeft(word, searchBrackets)
				unspaced = append(unspaced, strings.TrimRight(word, searchBrackets+".:!?…．｡"))
			} else {
				ordinary = append(ordinary, word)
			}
		}
	}
	return ordinary, unspaced
}

func isSoutheastAsianLetter(r rune) bool {
	return unicode.IsLetter(r) && unicode.In(r, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

const searchBrackets = "\"'“”‘’「」『』《》〈〉【】（）()[]"

func splitSearchField(field string) []string {
	var words []string
	start := 0
	for i, r := range field {
		if !strings.ContainsRune(",;，、；：。！？", r) ||
			r == ',' && i > 0 && i+1 < len(field) && isASCIIDigit(field[i-1]) && isASCIIDigit(field[i+1]) {
			continue
		}
		if i > start {
			words = append(words, field[start:i])
		}
		start = i + len(string(r))
	}
	if start < len(field) {
		words = append(words, field[start:])
	}
	return words
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
