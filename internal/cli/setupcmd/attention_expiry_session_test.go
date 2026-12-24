package setupcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestE2E_LegacyStartSupersedesNativeSession(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "native session")
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	cli.Flags.Workspace = dir
	d := &liveAttnDaemon{cmd: cmd}
	require.NoError(t, attnStartSession(d, ref, "old-session"))
	attnStart(d, ref)
	require.NoError(t, attnEndSession(d, ref, "old-session"))
	value, ok := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, ok)
	assert.Equal(t, attnValueOK, value)
}
