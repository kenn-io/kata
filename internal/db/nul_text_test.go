package db

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNULTextLocationDecodesEscapes(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		found             bool
	}{
		{"nested text", `{"comments":[{"body":"fine"},{"body":"cut\u0000off"}]}`, "/comments/1/body", true},
		{"object key", `{"metadata":{"a\u0000b":1}}`, "/metadata/a\x00b", true},
		{"after an escaped backslash", `{"body":"\\\u0000"}`, "/body", true},
		{"escaped backslash before u0000", `{"body":"the escape \\u0000 as text"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			location, found := NULTextLocation(jsontext.Value(tc.value))
			assert.Equal(t, tc.found, found)
			assert.Equal(t, tc.want, location)
		})
	}
}
