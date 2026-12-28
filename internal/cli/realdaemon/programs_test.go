package realdaemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { os.Exit(RunTests(m)) }

// The program at the path can be a link to this test program, so installing over
// it must not write through the link.
func TestInstallProgramKeepsItsSource(t *testing.T) {
	source, err := os.Executable()
	require.NoError(t, err)
	before, err := os.Stat(source)
	require.NoError(t, err)
	path := InstallProgram(t, filepath.Join(t.TempDir(), "program"))
	require.Equal(t, path, InstallProgram(t, path))
	for _, name := range []string{source, path} {
		after, err := os.Stat(name)
		require.NoError(t, err)
		require.Equal(t, before.Size(), after.Size())
	}
}
