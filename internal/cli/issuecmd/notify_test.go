package issuecmd

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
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

// Another agent can close the issue or notify somebody else at the same time.
// One patch of one slot, without a revision, cannot undo that or fail on it.
func TestNotifySendsOneNarrowPatch(t *testing.T) {
	d := newNotifyDaemon(t, notifiedIssue(`{"notify.b3Bz":{"from":"agent-b","message":"check rollout"}}`))
	assert.Equal(t, "OK notify aaa1 to=reviewer changed=true\n",
		d.Output("--as", "agent-a", "--agent", "notify", "aaa1", "--to", " reviewer ", "--message", "review it"))
	patch := requireSlotPatch(t, d, inboxReviewerKey, `{"from":"agent-a","message":"review it"}`)
	assert.Equal(t, "agent-a", patch.Body.Actor)
	assert.Nil(t, patch.Body.Guard)
	assert.Equal(t, "notified aaa1 for reviewer\n", d.Output("notify", "aaa1", "--to", "reviewer", "--message", "review it"))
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
	patch := requireSlotPatch(t, d, inboxReviewerKey, `{"from":"operator","message":"review it"}`)
	assert.Equal(t, "operator", patch.Body.Actor)
}

func TestNotifyRejectsClosedButClearIsAllowed(t *testing.T) {
	closed := notifiedIssue(`{"` + inboxReviewerKey + `":{"from":"agent-a","message":"look before close"}}`)
	closed.Status = "closed"

	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(closed))
	_, _, err := d.Run("notify", "aaa1", "--to", "reviewer", "--message", "too late")
	assert.Equal(t, "cannot notify on a closed issue", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)

	for _, guard := range [][]string{nil, {"--if-from", "agent-a"}} {
		d := newNotifyDaemon(t, closed)
		assert.Equal(t, "cleared aaa1 for reviewer\n", d.Output(append([]string{"notify", "aaa1", "--to", "reviewer", "--clear"}, guard...)...))
		requireSlotPatch(t, d, inboxReviewerKey, `null`)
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
	requireSlotPatch(t, d, inboxReviewerKey, `{"from":"sender","message":"`+limit+`"}`)
	assert.Empty(t, d.Requests(http.MethodPost, notificationPath))
}
