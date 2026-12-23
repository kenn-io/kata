package issuecmd

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestDelete_ForceWithConfirmSoftDeletes(t *testing.T) {
	f := realdaemon.NewFixture(t)
	short := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	require.NoError(t, f.Execute("delete", short, "--force", "--confirm", "DELETE kata#"+short))
	assert.Contains(t, f.Buf.String(), "deleted")
}

func TestDelete_AgentUndoUsesQualifiedRef(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	body := []byte(`{"issue":{"short_id":"abc4","qualified_id":"other#abc4","title":"to be deleted","status":"open"},"changed":true}`)

	require.NoError(t, printDestructive(cmd, "other#abc4", "other", "delete", body))

	out := buf.String()
	assert.Contains(t, out, "Undo: kata restore other#abc4 --agent")
	assert.NotContains(t, out, "Undo: kata restore abc4 --agent")
}

func TestDelete_AgentUndoQuotesQualifiedRefForShell(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputAgent
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	body := []byte(`{"issue":{"short_id":"abc4","qualified_id":"Kata Tracker#abc4","title":"to be deleted","status":"open"},"changed":true}`)

	require.NoError(t, printDestructive(cmd, "Kata Tracker#abc4", "Kata Tracker", "delete", body))

	out := buf.String()
	assert.Contains(t, out, "Undo: kata restore 'Kata Tracker#abc4' --agent")
	assert.NotContains(t, out, "Undo: kata restore Kata Tracker#abc4 --agent")
}

var deletePath = fakeIssuePath("abc4", "/actions/delete")

func TestDeleteSendsItsConfirmationAndReason(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "to be deleted")))
	d.Respond("POST "+deletePath, fakeMutationWith(t, fakeIssue("abc4", "to be deleted"), nil))
	args := []string{"--as", "worker", "delete", "abc4", "--force", "--confirm", "DELETE example-project#abc4", "--reason", "duplicate of the import task"}

	assert.Equal(t, "example-project#abc4 deleted (use `kata restore example-project#abc4` to undo)\n", d.Output(args...))
	assert.Equal(t, "OK delete abc4\nIssue: abc4 \"to be deleted\"\nStatus: deleted\nDeleted: true\nUndo: kata restore example-project#abc4 --agent\n",
		d.Output(append([]string{"--agent"}, args...)...))

	for _, r := range d.Requests(http.MethodPost, deletePath) {
		var got api.DestructiveActionRequest
		r.Decode(t, &got.Body)
		assert.Equal(t, "worker", got.Body.Actor)
		assert.Equal(t, "duplicate of the import task", got.Body.Reason)
		assert.Equal(t, "DELETE example-project#abc4", r.Header.Get("X-Kata-Confirm"))
	}
}

// No case may send the delete. The fake daemon fails the test if one does.
func TestDeleteStopsBeforeTheRequest(t *testing.T) {
	clitest.StubIsTTY(t, false)
	for _, tc := range []struct {
		name, version string
		args          []string
		exit          int
		code, message string
	}{
		{"no --force", "999.0.0", nil, cli.ExitValidation, "validation", "deletion requires --force"},
		{"no confirmation without a terminal", "999.0.0", []string{"--force"}, cli.ExitConfirm, "confirm_required", `pass --confirm "DELETE example-project#abc4"`},
		{"old daemon cannot record a reason", "0.72.0", []string{"--force", "--confirm", "DELETE example-project#abc4", "--reason", "duplicate"}, cli.ExitValidation, "daemon_api_too_old", "requires daemon API 0.73.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTwoProjectFakeDaemon(t, withAPIVersion(tc.version))
			d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "to be deleted")))
			_, _, err := d.Run(append([]string{"delete", "abc4"}, tc.args...)...)
			got := clitest.RequireCLIError(t, err, tc.exit)
			assert.Equal(t, tc.code, got.Code)
			assert.Contains(t, got.Message, tc.message)
		})
	}
}

// The daemon compares the confirmation, so the command must send what it was given.
func TestDeleteReportsAConfirmationMismatch(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "to be deleted")))
	d.RespondStatus("POST "+deletePath, http.StatusPreconditionFailed, fakeErrorHint("confirm_mismatch", "confirmation does not match", ""))
	_, _, err := d.Run("delete", "abc4", "--force", "--confirm", "DELETE wrong")
	assert.Equal(t, "confirm_mismatch", clitest.RequireCLIError(t, err, cli.ExitConfirm).Code)
	assert.Equal(t, "DELETE wrong", d.Request(http.MethodPost, deletePath).Header.Get("X-Kata-Confirm"))
}
