package db

import (
	"strings"

	"go.kenn.io/kit/search/lexical"
)

// SearchWords separates words that can also match inside unspaced text.
// Keep punctuation within identifiers such as C#中, .NET版, and 1,000元.
func SearchWords(fields []string) (ordinary, cjk []string) {
	scripts := lexical.EnableCharacterPhrase()
	for _, field := range fields {
		if scripts.IndexFor(field) != lexical.IndexCJK {
			ordinary = append(ordinary, field)
			continue
		}
		for _, word := range splitSearchField(field) {
			if scripts.IndexFor(word) == lexical.IndexCJK {
				word = strings.TrimLeft(word, searchBrackets)
				cjk = append(cjk, strings.TrimRight(word, searchBrackets+".:!?"))
			} else {
				ordinary = append(ordinary, word)
			}
		}
	}
	return ordinary, cjk
}

const searchBrackets = "\"'“”‘’「」『』《》〈〉【】（）()[]"

func splitSearchField(field string) []string {
	var words []string
	start := 0
	for i, r := range field {
		if !strings.ContainsRune(",;，、；：。！？", r) ||
			r == ',' && i > 0 && i+1 < len(field) && isASCIIAlnum(field[i-1]) && isASCIIAlnum(field[i+1]) {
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

func isASCIIAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
