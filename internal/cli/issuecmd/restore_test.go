package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestRestore_ClearsDeletedAt(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssue(t, env, pid, "delete me")

	clitest.RunCLI(t, env, dir, "delete", short, "--force", "--confirm", "DELETE kata#"+short)
	output := clitest.RunCLI(t, env, dir, "restore", short)
	assert.Contains(t, output, "restored")
	assert.Equal(t, "open", clitest.FetchIssueViaHTTP(t, env, pid, short).Issue.Status, "a deleted issue is not found")
}

func TestRestoreOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	path := fakeIssuePath("abc4", "/actions/restore")
	d.Respond("POST "+path, fakeMutationWith(t, fakeIssue("abc4", "delete me"), nil))
	assert.Equal(t, "abc4 restored\n", d.Output("--as", "worker", "restore", "abc4"))
	var got api.RestoreRequest
	d.Request(http.MethodPost, path).Decode(t, &got.Body)
	assert.Equal(t, "worker", got.Body.Actor)
	assert.Equal(t, "OK restore abc4 changed=true\nIssue: abc4 \"delete me\"\nStatus: open\nDeleted: false\n", d.Output("--agent", "restore", "abc4"))
}
