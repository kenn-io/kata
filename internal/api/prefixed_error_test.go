package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParsePrefixedErrorEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, raw, prefix string
		body              ErrorBody
		ok                bool
	}{
		{"raw", `{"error":{"code":"refused","message":"problem","hint":"retry"}}`, "", ErrorBody{Code: "refused", Message: "problem", Hint: "retry"}, true},
		{"prefix", `hub: {"error":{"code":"refused"}}`, "hub: ", ErrorBody{Code: "refused"}, true},
		{"empty fields", `{"error":{}}`, "", ErrorBody{}, true},
		{"malformed", `hub: {bad`, "", ErrorBody{}, false},
		{"plain", "hub offline", "", ErrorBody{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix, body, ok := ParsePrefixedErrorEnvelope(tc.raw)
			assert.Equal(t, tc.prefix, prefix)
			assert.Equal(t, tc.body, body)
			assert.Equal(t, tc.ok, ok)
		})
	}
}
