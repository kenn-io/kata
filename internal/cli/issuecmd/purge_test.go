package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestPurgeSendsItsConfirmationAndReason(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "vaporize")))
	path := fakeIssuePath("abc4", "/actions/purge")
	var response api.PurgeResponse
	response.Body.PurgeLog.IssueTitle = "vaporize"
	d.Respond("POST "+path, response)
	args := []string{"--as", "worker", "purge", "abc4", "--force", "--confirm", "PURGE example-project#abc4", "--reason", "spam test data"}

	assert.Equal(t, "example-project#abc4 purged (irreversible)\n", d.Output(args...))
	assert.Equal(t, "OK purge example-project#abc4\nIssue: example-project#abc4 vaporize\nStatus: purged\n", d.Output(append([]string{"--agent"}, args...)...))

	for _, r := range d.Requests(http.MethodPost, path) {
		var got api.DestructiveActionRequest
		r.Decode(t, &got.Body)
		assert.Equal(t, "worker", got.Body.Actor)
		assert.Equal(t, "spam test data", got.Body.Reason)
		assert.Equal(t, "PURGE example-project#abc4", r.Header.Get("X-Kata-Confirm"))
	}
	// A deleted issue can still be purged, so the lookup must find it.
	for _, r := range d.Requests(http.MethodGet, fakeIssuePath("abc4", "")) {
		assert.Equal(t, "true", r.Query.Get("include_deleted"))
	}
}

// No case may send the purge. The fake daemon fails the test if one does.
func TestPurgeStopsBeforeTheRequest(t *testing.T) {
	clitest.StubIsTTY(t, false)
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "vaporize")))

	_, _, err := d.Run("purge", "abc4")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "purge requires --force")

	_, _, err = d.Run("purge", "abc4", "--force")
	got := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, "confirm_required", got.Code)
	assert.Contains(t, got.Message, `pass --confirm "PURGE example-project#abc4"`)
}
