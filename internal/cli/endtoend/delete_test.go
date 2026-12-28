package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestDelete_ForceWithConfirmSoftDeletes(t *testing.T) {
	f := realdaemon.NewFixture(t)
	short := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "to be deleted")

	require.NoError(t, f.Execute("delete", short, "--force", "--confirm", "DELETE kata#"+short))
	assert.Contains(t, f.Buf.String(), "deleted")
}
