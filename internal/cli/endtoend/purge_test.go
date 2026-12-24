package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestPurge_ForceWithConfirmRemovesEverything(t *testing.T) {
	f := realdaemon.NewFixture(t)
	short := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "vaporize")

	require.NoError(t, f.Execute("purge", short, "--force", "--confirm", "PURGE kata#"+short))
	assert.Contains(t, f.Buf.String(), "purged")
}
