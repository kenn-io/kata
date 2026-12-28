package endtoend

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func notificationMetadata(t *testing.T, raw jsontext.Value) map[string]string {
	t.Helper()
	var metadata map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(raw, &metadata))
	values := make(map[string]string, len(metadata))
	for key, value := range metadata {
		values[key] = string(value)
	}
	return values
}

func issueMetadataJSON(t *testing.T, out string) jsontext.Value {
	t.Helper()
	var response struct {
		Issue struct {
			Metadata jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &response))
	return response.Issue.Metadata
}

func TestNotifyStoresReplacesAndClearsOneRecipient(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "review the callback")

	realdaemon.RunCLIAs(t, env, dir, "agent-a", "notify", ref,
		"--to", " reviewer ", "--message", "first pass")
	realdaemon.RunCLIAs(t, env, dir, "agent-b", "notify", ref,
		"--to", "ops", "--message", "check rollout")
	realdaemon.RunCLIAs(t, env, dir, "agent-c", "notify", ref,
		"--to", "reviewer", "--message", "second pass")

	metadata := notificationMetadata(t, issueMetadataJSON(t, realdaemon.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.JSONEq(t, `{"from":"agent-c","message":"second pass"}`, metadata["notify.cmV2aWV3ZXI"])
	assert.JSONEq(t, `{"from":"agent-b","message":"check rollout"}`, metadata["notify.b3Bz"])

	realdaemon.RunCLI(t, env, dir, "notify", ref, "--to", "reviewer", "--clear")
	metadata = notificationMetadata(t, issueMetadataJSON(t, realdaemon.RunCLI(t, env, dir, "--json", "show", ref)))
	assert.NotContains(t, metadata, "notify.cmV2aWV3ZXI")
	assert.Contains(t, metadata, "notify.b3Bz")
}
