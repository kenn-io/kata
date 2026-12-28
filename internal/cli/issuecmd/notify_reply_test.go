package issuecmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestNotifyAboutACommentAndBroadcast(t *testing.T) {
	const comment = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	d := newBoundFakeDaemon(t)
	respondNotify(d, notifiedIssue(`{}`), true, "reader")
	assert.Equal(t, "notified example-project#aaa1 for reader\n", d.Output("--as", "worker", "notify", "aaa1", "--to", "reader", "--re", comment, "--message", "inspect"))
	body := notifyRequest(t, d).Body
	assert.Equal(t, "worker", body.Actor)
	assert.Equal(t, "reader", body.To)
	assert.Equal(t, comment, body.Re)
	assert.Equal(t, "inspect", body.Message)
	assert.False(t, body.Broadcast)
	assert.Nil(t, body.Replace)
	assert.Nil(t, body.ScheduledOn)

	// The daemon chooses who a broadcast reaches, so the output names them.
	d = newBoundFakeDaemon(t)
	respondNotify(d, notifiedIssue(`{}`), true, "owner", "reader", "reader/review")
	assert.Equal(t, "broadcast example-project#aaa1 for owner,reader,reader/review\n",
		d.Output("notify", "aaa1", "--broadcast", "--teammates", "--re", comment, "--message", "all inspect"))
	body = notifyRequest(t, d).Body
	assert.True(t, body.Broadcast)
	assert.True(t, body.Teammates)
	assert.Empty(t, body.To)
	assert.Equal(t, comment, body.Re)
	assert.Contains(t, d.Output("--json", "notify", "aaa1", "--broadcast", "--message", "again"), `"recipients":["owner","reader","reader/review"]`)
}

func TestNotifyAdvancedFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--broadcast", "--to", "reader", "--message", "inspect"},
		{"--teammates", "--to", "reader", "--message", "inspect"},
		{"--clear", "--to", "reader", "--re", "c:abc123"},
		{"--clear", "--broadcast"},
		{"--to", "reader", "--message", "m", "--if-from", "a"},
		{"--to", "reader", "--clear", "--no-replace"},
		{"--broadcast", "--message", "m", "--no-replace"},
		{"--to", "reader", "--clear", "--if-from", " "},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			clitest.ResetFlags(t)
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), append([]string{"notify", "abcd"}, args...)...)
			_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
		})
	}
}
