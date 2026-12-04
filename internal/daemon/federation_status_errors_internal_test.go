package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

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
		{"structured data", `hub: {"status":409,"error":{"code":"unsupported","message":"upgrade","data":{"features":["cron"]}}}`, `hub: unsupported: upgrade {"status":409,"error":{"code":"unsupported","message":"upgrade","data":{"features":["cron"]}}}`},
		{"unknown error field", `hub: {"error":{"code":"problem","message":"failed","detail":"useful"}}`, `hub: problem: failed {"error":{"code":"problem","message":"failed","detail":"useful"}}`},
		{"unknown envelope field", `hub: {"error":{"code":"problem","message":"failed"},"trace":"abc"}`, `hub: problem: failed {"error":{"code":"problem","message":"failed"},"trace":"abc"}`},
		{"plain", "hub offline", "hub offline"},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, readableFederationStatusErrors(tc.input)) })
	}
}
