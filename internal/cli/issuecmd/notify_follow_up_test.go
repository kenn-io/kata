package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// The request and the date travel together, so that neither is saved alone.
func TestNotifyFollowUpSendsTheDateAndPrintsTheStoredOne(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondNotify(d, notifiedIssue(`{"scheduled_on":"2099-11-10"}`), false, "alex-outside")
	notify := []string{"notify", "aaa1", "--to", "alex-outside", "--message", "Please decide", "--follow-up", "2099-11-10T00:00"}

	assert.Empty(t, d.Output(append([]string{"--agent", "--quiet"}, notify...)...))
	body := notifyRequest(t, d).Body
	assert.Equal(t, new("2099-11-10T00:00"), body.ScheduledOn)
	assert.Equal(t, "alex-outside", body.To)
	assert.Equal(t, "Please decide", body.Message)

	assert.Equal(t, "OK notify example-project#aaa1 to=alex-outside changed=false scheduled_on=2099-11-10\n", d.Output(append([]string{"--agent"}, notify...)...))
	assert.Equal(t, "notified example-project#aaa1 for alex-outside scheduled_on=2099-11-10\n", d.Output(notify...))
	out := d.Output(append([]string{"--json"}, notify...)...)
	assert.Contains(t, out, `"metadata":{"scheduled_on":"2099-11-10"}`)
	assert.Contains(t, out, `"changed":false`)
}

// Commands without --follow-up leave the date alone and do not print it.
func TestNotifyWithoutFollowUpIgnoresTheDate(t *testing.T) {
	d := newNotifyDaemon(t, notifiedIssue(`{"scheduled_on":"2099-11-10"}`))
	assert.Equal(t, "OK notify example-project#aaa1 to=reviewer changed=true\n", d.Output("--as", "agent-a", "--agent", "notify", "aaa1", "--to", "reviewer", "--message", "Again"))
	requireSlotPatch(t, d, clitest.InboxReviewerKey, `{"from":"agent-a","message":"Again"}`)

	d = newNotifyDaemon(t, notifiedIssue(`{"scheduled_on":"2099-11-10"}`))
	assert.Equal(t, "cleared example-project#aaa1 for reviewer\n", d.Output("notify", "aaa1", "--to", "reviewer", "--clear"))
	requireSlotPatch(t, d, clitest.InboxReviewerKey, `null`)
}

func TestNotifyFollowUpRejectsInvalidDates(t *testing.T) {
	const conflict = "--follow-up cannot be combined with --clear or --broadcast"
	const blank = "--follow-up requires a date or time; use kata schedule <ref> - to clear the date"
	for _, tc := range []struct {
		want string
		args []string
	}{
		{blank, []string{"--to", "alex", "--message", "Replace", "--follow-up", ""}},
		{blank, []string{"--to", "alex", "--message", "Replace", "--follow-up", "-"}},
		{conflict, []string{"--to", "alex", "--clear", "--follow-up", "2099-11-11"}},
		{conflict, []string{"--broadcast", "--message", "All", "--follow-up", "2099-11-11"}},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"notify", "aaa1"}, tc.args...)...)
		assert.Equal(t, tc.want, clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
	}

	d := newBoundFakeDaemon(t)
	respondError(d, "POST "+notificationPath, http.StatusBadRequest, api.ErrorBody{Code: "validation", Message: "scheduled_on must be a date"})
	_, _, err := d.Run("notify", "aaa1", "--to", "alex", "--message", "Replace", "--follow-up", "monday")
	assert.Equal(t, "scheduled_on must be a date", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
}
