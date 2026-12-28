package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestRestore_ClearsDeletedAt(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "delete me")

	realdaemon.RunCLI(t, env, dir, "delete", short, "--force", "--confirm", "DELETE kata#"+short)
	output := realdaemon.RunCLI(t, env, dir, "restore", short)
	assert.Contains(t, output, "restored")
	assert.Equal(t, "open", realdaemon.FetchIssueViaHTTP(t, env, pid, short).Issue.Status, "a deleted issue is not found")
}
