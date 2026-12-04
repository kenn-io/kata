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

func TestReadableHubErrors(t *testing.T) {
	const cursor = `hub /pull: {"error":{"code":"cursor_ahead","message":"cursor ahead","hint":"rejoin"}}`
	const readable = "hub /pull: cursor_ahead: cursor ahead. rejoin"
	const schema = `hub /push: {"error":{"code":"schema_refusal","message":"upgrade"}}`
	const proxy = `hub /push: {"message":"request too large"}`
	for _, tc := range []struct{ name, input, want string }{
		{"cursor", cursor, readable},
		{"joined", schema + "\n" + cursor, "hub /push: schema_refusal: upgrade\n" + readable},
		{"proxy", proxy + "\n" + cursor, proxy + "\n" + readable},
		{"malformed", `hub: {bad`, `hub: {bad`},
		{"missing code", `hub: {"error":{"message":"problem"}}`, `hub: {"error":{"message":"problem"}}`},
		{"missing message", `hub: {"error":{"code":"problem"}}`, `hub: {"error":{"code":"problem"}}`},
		{"plain", "hub offline", "hub offline"},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, ReadableHubErrors(tc.input)) })
	}
}
