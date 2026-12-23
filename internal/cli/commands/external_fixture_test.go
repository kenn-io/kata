package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

var externalFixtures struct {
	sync.Mutex
	dir      string
	binaries map[string]string
}

// Compile and share test binaries before their behavioral deadlines start.
func externalFixtureBinary(t *testing.T, name string) string {
	t.Helper()
	return testBinary(t, name, "./testdata/"+name)
}

// kataTestBinary returns the kata v0.1.0 build that tests share, because linking
// one per test takes a large part of the package's time limit. It has no commit,
// which keeps telemetry off.
func kataTestBinary(t *testing.T) string {
	t.Helper()
	return testBinary(t, "kata-v0.1.0", "-buildvcs=false", "-ldflags", "-X go.kenn.io/kata/internal/version.Version=v0.1.0", "go.kenn.io/kata/cmd/kata")
}

func testBinary(t *testing.T, name string, args ...string) string {
	t.Helper()
	externalFixtures.Lock()
	defer externalFixtures.Unlock()
	if bin := externalFixtures.binaries[name]; bin != "" {
		return bin
	}
	if externalFixtures.dir == "" {
		dir, err := os.MkdirTemp("", "kata-contract-fixtures-")
		require.NoError(t, err)
		externalFixtures.dir = dir
		externalFixtures.binaries = map[string]string{}
	}
	filename := name
	if runtime.GOOS == "windows" {
		filename += ".exe"
	}
	bin := filepath.Join(externalFixtures.dir, filename)
	//nolint:gosec // Fixed test build arguments and owned binary destination.
	output, err := exec.CommandContext(t.Context(), "go", append([]string{"build", "-o", bin}, args...)...).CombinedOutput()
	require.NoError(t, err, "build test binary: %s", output)
	externalFixtures.binaries[name] = bin
	return bin
}
func cleanupExternalFixtures() error {
	if externalFixtures.dir == "" {
		return nil
	}
	return os.RemoveAll(externalFixtures.dir)
}
