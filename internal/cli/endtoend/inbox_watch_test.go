package endtoend

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestInboxShowsEachRecipientItsOwnRequest(t *testing.T) {
	env, dir, _, ref := realdaemon.SetupWorkspaceWithIssue(t, "Attention finding")
	recipients := []string{"coordinator", "coordinator/worker", "coordinator/sibling"}
	for _, recipient := range recipients {
		realdaemon.RunCLI(t, env, dir, "notify", ref, "--to", recipient, "--message", recipient)
	}
	// Reading does not acknowledge the request or those of the others.
	for _, recipient := range recipients {
		var snapshot struct {
			Recipient string `json:"recipient"`
			Requests  []struct {
				Ref     string `json:"ref"`
				Message string `json:"message"`
			} `json:"requests"`
		}
		require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "inbox", "--for", recipient, "--json")), &snapshot))
		require.Equal(t, recipient, snapshot.Recipient)
		require.Len(t, snapshot.Requests, 1)
		require.Equal(t, recipient, snapshot.Requests[0].Message)
	}
}
