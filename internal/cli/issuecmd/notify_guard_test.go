package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestNotifyNoReplaceReportsHeldRequest(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondError(d, "POST "+notificationPath, http.StatusConflict, api.ErrorBody{
		Code: "notification_held", Message: "recipient already has an unanswered request on this issue", Hint: "send with replace omitted",
		Data: api.JSONMap{"from": "agent-a", "message": "first pass"},
	})
	_, _, err := d.Run("--as", "agent-b", "notify", "aaa1", "--to", "reviewer", "--message", "second pass", "--no-replace")
	ce := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "notification_held", ce.Code)
	assert.Equal(t, "recipient already has an unanswered request on this issue: from agent-a: first pass", ce.Message)
	assert.Equal(t, "send without --no-replace to replace it, or wait for it to be cleared", ce.Hint)
	body := notifyRequest(t, d).Body
	assert.Equal(t, new(false), body.Replace)
	assert.Equal(t, "agent-b", body.Actor)
	assert.Equal(t, "reviewer", body.To)
	assert.Equal(t, "second pass", body.Message)
}

// An older daemon ignores a field that it does not know. It would replace the
// request, or drop the date, and report success.
func TestNotifyRejectsOldDaemonBeforeItWrites(t *testing.T) {
	for _, tc := range []struct{ version, flag, value, want string }{
		{"0.77.0", "--no-replace", "", "notify --no-replace requires daemon API 0.78.0"},
		{"0.116.0", "--follow-up", "2099-11-10", "notify --follow-up requires daemon API 0.120.0"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			args := []string{"notify", "aaa1", "--to", "reviewer", "--message", "m", tc.flag}
			if tc.value != "" {
				args = append(args, tc.value)
			}
			_, _, err := newBoundFakeDaemon(t, withAPIVersion(tc.version)).Run(args...)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, "daemon_api_too_old", ce.Code)
			assert.Contains(t, ce.Message, tc.want)
		})
	}
}

func TestNotificationAPIErrorShowsStoredFederatedSender(t *testing.T) {
	const stored = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	body := []byte(`{"status":409,"error":{"code":"notification_held","message":"held","data":{"from":"` + stored + `","message":"first pass"}}}`)

	cli := notificationAPIError(http.StatusConflict, body)

	assert.Equal(t, "held: from "+stored+": first pass", cli.Message)
}

// The command compares the full stored sender. The guard makes the daemon
// refuse the clear if the request changed after the command read it.
func TestNotifyClearIfFrom(t *testing.T) {
	const federated = `{"from":"` + federatedSender + `","message":"look"}`
	const teammate = `{"from":"lead","teammate":"reviewer","message":"replacement"}`
	for _, tc := range []struct {
		name, slot, from string
		cleared          bool
	}{
		{"display name of a federated sender", federated, "Ana", false},
		{"full federated sender", federated, federatedSender, true},
		{"another teammate", teammate, "lead/tester", false},
		{"teammate address", teammate, "lead/reviewer", false},
		{"actor of a teammate", teammate, "lead", true},
		{"malformed", `{"from":42}`, "lead", false},
		// The daemon leaves out a slot that the caller may not see.
		{"hidden or missing", "", "lead", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := `{}`
			if tc.slot != "" {
				metadata = `{"` + clitest.InboxReviewerKey + `":` + tc.slot + `}`
			}
			d := newNotifyDaemon(t, notifiedIssue(metadata))
			out := d.Output("notify", "aaa1", "--to", "reviewer", "--clear", "--if-from", tc.from)
			require.Len(t, d.Requests(http.MethodGet, fakeIssuesPath+"/aaa1"), 1)
			if !tc.cleared {
				assert.Equal(t, "left unchanged example-project#aaa1 for reviewer\n", out)
				assert.Empty(t, d.Requests(http.MethodPost, fakeIssuesPath+"/aaa1/metadata"))
				return
			}
			assert.Equal(t, "cleared example-project#aaa1 for reviewer\n", out)
			guard := requireSlotPatch(t, d, clitest.InboxReviewerKey, `null`).Body.Guard
			require.NotNil(t, guard)
			assert.Equal(t, clitest.InboxReviewerKey, guard.Key)
			require.NotNil(t, guard.IfValue)
			assert.JSONEq(t, tc.slot, *guard.IfValue)
		})
	}
}

func TestNotifyClearIfFromReportsARequestThatChangedMeanwhile(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(notifiedIssue(`{"`+clitest.InboxReviewerKey+`":{"from":"lead","message":"look"}}`)))
	respondError(d, "POST "+fakeIssuesPath+"/aaa1/metadata", http.StatusConflict, api.ErrorBody{Code: "metadata_guard_failed", Message: "value changed"})
	assert.Equal(t, "left unchanged example-project#aaa1 for reviewer\n", d.Output("notify", "aaa1", "--to", "reviewer", "--clear", "--if-from", "lead"))
}
