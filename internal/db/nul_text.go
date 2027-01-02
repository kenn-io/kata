package db

import (
	"bytes"
	"encoding/json/jsontext"
	"strings"
)

// NULTextLocation returns the JSON pointer of the first string or object key in
// value that holds a NUL character, which PostgreSQL can't store. It decodes
// the JSON, because an escaped backslash followed by u0000 is ordinary text.
func NULTextLocation(value jsontext.Value) (string, bool) {
	// JSON can write the character only as this escape.
	if !bytes.Contains(value, []byte(`\u0000`)) {
		return "", false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	for {
		token, err := decoder.ReadToken()
		if err != nil {
			return "", false
		}
		if token.Kind() == jsontext.KindString && strings.ContainsRune(token.String(), 0) {
			return string(decoder.StackPointer()), true
		}
	}
}
