package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestDigest_HumanRender(t *testing.T) {
	f := realdaemon.NewFixture(t)
	first := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "first")
	second := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "second")

	require.NoError(t, f.Execute("digest", "--since", "1h"))
	out := f.Buf.String()
	assert.Contains(t, out, "digest ")
	assert.Contains(t, out, "created=2")
	// Each issue should appear by its short_id (not a numeric ref).
	assert.Contains(t, out, first)
	assert.Contains(t, out, second)
	assert.Contains(t, out, "created")
}
