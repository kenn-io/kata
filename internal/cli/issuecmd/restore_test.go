package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
)

func TestRestoreOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	path := fakeIssuePath("abc4", "/actions/restore")
	d.Respond("POST "+path, fakeMutationWith(t, fakeIssue("abc4", "delete me"), nil))
	assert.Equal(t, "example-project#abc4 restored\n", d.Output("--as", "worker", "restore", "abc4"))
	var got api.RestoreRequest
	d.Request(http.MethodPost, path).Decode(t, &got.Body)
	assert.Equal(t, "worker", got.Body.Actor)
	assert.Equal(t, "OK restore example-project#abc4 changed=true\nIssue: example-project#abc4 \"delete me\"\nStatus: open\nDeleted: false\n", d.Output("--agent", "restore", "abc4"))
}
