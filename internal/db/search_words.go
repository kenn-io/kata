package db

import (
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
)

// SearchWords separates words that can also match inside unspaced text.
// Keep punctuation within identifiers such as C#中 and node.js版.
func SearchWords(fields []string) (ordinary, cjk []string) {
	scripts := lexical.EnableCharacterPhrase()
	for _, field := range fields {
		if scripts.IndexFor(field) != lexical.IndexCJK {
			ordinary = append(ordinary, field)
			continue
		}
		for _, word := range strings.FieldsFunc(field, func(r rune) bool { return strings.ContainsRune(",;，、；：。！？", r) }) {
			if scripts.IndexFor(word) == lexical.IndexCJK {
				cjk = append(cjk, strings.TrimFunc(word, unicode.IsPunct))
			} else {
				ordinary = append(ordinary, word)
			}
		}
	}
	return ordinary, cjk
}
