package commands

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestNotifyClearIfFromMismatchJSONMutationResult(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "guarded clear")
	clitest.RunCLIAs(t, env, dir, "agent-a", "notify", ref, "--to", "reader", "--message", "look")
	out, err := clitest.RunCLICapture(t, env, dir, "--json", "notify", ref, "--to", "reader", "--clear", "--if-from", "agent-b")
	require.NoError(t, err)
	var result struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
		Changed *bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, ref, result.Issue.ShortID)
	require.NotNil(t, result.Changed, "notification mutations include changed")
	require.False(t, *result.Changed)
}
