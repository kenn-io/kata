package daemon_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/testenv"
)

func TestSetupOneIssueUsesFastLocalBinding(t *testing.T) {
	env := testenv.New(t)
	pid, issueID := daemontest.SetupOneIssue(t, env)
	require.NotZero(t, issueID)

	aliases, err := env.DB.ProjectAliases(t.Context(), pid)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	require.Equal(t, "local", aliases[0].AliasKind)
	require.NoDirExists(t, filepath.Join(strings.TrimPrefix(aliases[0].AliasIdentity, "local://"), ".git"))
}
