package hooks

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// hookprobeEnv makes this test binary act as the hookprobe program. Hook
// commands inherit it from the test process.
const hookprobeEnv = "KATA_TEST_HOOKPROBE"

func TestMain(m *testing.M) {
	if os.Getenv(hookprobeEnv) == "1" {
		runHookprobe()
		return
	}
	if err := os.Setenv(hookprobeEnv, "1"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// hookprobePath returns the program that runs hookprobe subcommands.
func hookprobePath(t testing.TB) string {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	return path
}
