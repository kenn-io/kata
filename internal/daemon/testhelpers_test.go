package daemon_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
)

func TestBootstrapProjectUsesFastLocalBinding(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t)
	require.NotZero(t, projectID)
	require.NoDirExists(t, filepath.Join(h.Dir, ".git"))

	aliases, err := h.DB().ProjectAliases(t.Context(), projectID)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	require.Equal(t, "local", aliases[0].AliasKind)
}
