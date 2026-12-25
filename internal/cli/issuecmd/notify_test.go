package issuecmd

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// Another agent can close the issue or notify somebody else at the same time.
// One patch of one slot, without a revision, cannot undo that or fail on it.
func TestNotifySendsOneNarrowPatch(t *testing.T) {
	d := newNotifyDaemon(t, notifiedIssue(`{"notify.b3Bz":{"from":"agent-b","message":"check rollout"}}`))
	assert.Equal(t, "OK notify example-project#aaa1 to=reviewer changed=true\n",
		d.Output("--as", "agent-a", "--agent", "notify", "aaa1", "--to", " reviewer ", "--message", "review it"))
	patch := requireSlotPatch(t, d, clitest.InboxReviewerKey, `{"from":"agent-a","message":"review it"}`)
	assert.Equal(t, "agent-a", patch.Body.Actor)
	assert.Nil(t, patch.Body.Guard)
	assert.Equal(t, "notified example-project#aaa1 for reviewer\n", d.Output("notify", "aaa1", "--to", "reviewer", "--message", "review it"))
}

// The daemon records the owner of the token as the actor. The stored sender
// must be the same, whatever --as says.
func TestNotifyUsesAuthenticatedActor(t *testing.T) {
	d := newBoundFakeDaemon(t)
	issue := notifiedIssue(`{}`)
	respondShow(d, fakeShow(issue))
	respondMetadataPatch(d, issue)
	var instance api.InstanceResponse
	instance.Body.Auth.Actor = "operator"
	d.Respond("GET /api/v1/instance", instance)
	d.Output("--as", "agent-a", "notify", "aaa1", "--to", "reviewer", "--message", "review it")
	patch := requireSlotPatch(t, d, clitest.InboxReviewerKey, `{"from":"operator","message":"review it"}`)
	assert.Equal(t, "operator", patch.Body.Actor)
}

func TestNotifyRejectsClosedButClearIsAllowed(t *testing.T) {
	closed := notifiedIssue(`{"` + clitest.InboxReviewerKey + `":{"from":"agent-a","message":"look before close"}}`)
	closed.Status = "closed"

	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(closed))
	_, _, err := d.Run("notify", "aaa1", "--to", "reviewer", "--message", "too late")
	assert.Equal(t, "cannot notify on a closed issue", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)

	for _, guard := range [][]string{nil, {"--if-from", "agent-a"}} {
		d := newNotifyDaemon(t, closed)
		assert.Equal(t, "cleared example-project#aaa1 for reviewer\n", d.Output(append([]string{"notify", "aaa1", "--to", "reviewer", "--clear"}, guard...)...))
		requireSlotPatch(t, d, clitest.InboxReviewerKey, `null`)
	}
}

func TestNotifyValidatesRecipientAndMessageBeforeAnyRequest(t *testing.T) {
	limit := strings.Repeat("é", 512) // 1024 bytes
	for _, args := range [][]string{
		{"--to", " ", "--message", "hello"},
		{"--to", "review\ner", "--message", "hello"},
		{"--to", strings.Repeat("r", 129), "--message", "hello"},
		{"--to", "reviewer", "--message", ""},
		{"--to", "reviewer", "--message", "hello", "--clear"},
		{"--to", "reviewer", "--message", strings.Repeat("x", 1025)},
		{"--to", "reviewer", "--message", limit + "é"},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"notify", "aaa1"}, args...)...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}

	d := newNotifyDaemon(t, notifiedIssue(`{}`))
	d.Output("--as", "sender", "notify", "aaa1", "--to", "reviewer", "--message", limit)
	requireSlotPatch(t, d, clitest.InboxReviewerKey, `{"from":"sender","message":"`+limit+`"}`)
	assert.Empty(t, d.Requests(http.MethodPost, notificationPath))
}
