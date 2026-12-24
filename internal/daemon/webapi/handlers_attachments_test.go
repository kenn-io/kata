package webapi_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/testenv"
)

func TestUIAttachmentCapabilityFollowsDocbankConfiguration(t *testing.T) {
	for _, configured := range []bool{false, true} {
		var env *testenv.Env
		if configured {
			env, _ = daemontest.AttachmentEnv(t)
		} else {
			env = testenv.New(t)
		}
		code, raw := env.Get(t, "/api/v1/ui/snapshot?view=inbox")
		require.Equal(t, 200, code, string(raw))
		var snapshot struct {
			Capabilities api.UICapabilities `json:"capabilities"`
		}
		require.NoError(t, json.Unmarshal(raw, &snapshot))
		require.Equal(t, configured, snapshot.Capabilities.Attachments)
	}
}
