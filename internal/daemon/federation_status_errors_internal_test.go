package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadableHubErrors(t *testing.T) {
	const cursor = `hub /pull: {"error":{"code":"cursor_ahead","message":"cursor ahead","hint":"rejoin"}}`
	const readable = "hub /pull: cursor_ahead: cursor ahead. rejoin"
	for _, tc := range []struct{ name, input, want string }{
		{"cursor", cursor, readable},
		{"missing code", `hub: {"error":{"message":"problem"}}`, `hub: {"error":{"message":"problem"}}`},
		{"missing message", `hub: {"error":{"code":"problem"}}`, `hub: {"error":{"code":"problem"}}`},
		{"structured data", `hub: {"status":409,"error":{"code":"unsupported","message":"upgrade","data":{"features":["cron"]}}}`, `hub: unsupported: upgrade {"status":409,"error":{"code":"unsupported","message":"upgrade","data":{"features":["cron"]}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, readableFederationStatusErrors(tc.input)) })
	}
	t.Run("unknown fields", func(t *testing.T) {
		for _, raw := range []string{
			`{"error":{"code":"problem","message":"failed","detail":"useful"}}`,
			`{"error":{"code":"problem","message":"failed"},"trace":"abc"}`,
		} {
			assert.Equal(t, "hub: problem: failed "+raw, readableFederationStatusErrors("hub: "+raw))
		}
	})
}
