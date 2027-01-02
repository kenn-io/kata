package issuecmd

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

// A clear that leaves the request alone sends no change, so the command builds
// the reply. Scripts read the same shape as after a change.
func TestNotifyClearIfFromMismatchJSONMutationResult(t *testing.T) {
	issue := notifiedIssue(`{"` + clitest.InboxReviewerKey + `":{"from":"agent-a","message":"look"}}`)
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(issue))
	out := d.Output("--json", "notify", "aaa1", "--to", "reviewer", "--clear", "--if-from", "agent-b")
	var got struct {
		Issue   db.Issue `json:"issue"`
		Changed *bool    `json:"changed"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, issue, got.Issue)
	assert.Equal(t, new(false), got.Changed)
}
