package realdaemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

// InstallFakeBD puts a fake bd program first on PATH. It skips the test on
// Windows.
func InstallFakeBD(t *testing.T) {
	t.Helper()
	t.Setenv("KATA_TEST_BD_EXPORT", "")
	if runtime.GOOS == "windows" {
		t.Skip("fake bd is a POSIX shell script; beads-from-live-bd import isn't exercised on Windows")
	}
	bin := t.TempDir()
	path := filepath.Join(bin, "bd")
	script := `#!/bin/sh
set -eu
if [ -n "$KATA_TEST_BD_EXPORT" ]; then
  case "$1" in
    export) printf '%s\n' "$KATA_TEST_BD_EXPORT" ;;
    comments) echo '[]' ;;
    *) exit 2 ;;
  esac
elif [ "$1" = "export" ] && [ "$2" = "--no-memories" ]; then
cat <<'JSONL'
{"id":"b1","title":"Live bead","description":"Body from beads","status":"open","priority":1,"issue_type":"task","owner":"alice","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-01T10:00:00Z","labels":["Needs Review"],"comment_count":1,"dependencies":[{"depends_on_id":"external:other:api"},{"depends_on_id":"external:other:db"}]}
JSONL
elif [ "$1" = "comments" ] && [ "$2" = "b1" ] && [ "$3" = "--json" ]; then
cat <<'JSON'
[{"id":"c1","issue_id":"b1","author":"Bob","text":"Comment body from beads","created_at":"2026-05-01T11:00:00Z"}]
JSON
else
	echo "unexpected bd args: $*" >&2
	exit 2
fi
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755)) //nolint:gosec // test fixture: fake bd script needs executable bit
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

var externalFixtures struct {
	sync.Mutex
	dir      string
	binaries map[string]string
}

// ExternalFixtureBinary builds a program below the caller's testdata directory.
// Compile and share test binaries before their behavioral deadlines start.
func ExternalFixtureBinary(t *testing.T, name string) string {
	t.Helper()
	return TestBinary(t, name, "./testdata/"+name)
}

// KataTestBinary returns the kata v0.1.0 build that tests share, because linking
// one per test takes a large part of the package's time limit. It has no commit,
// which keeps telemetry off.
func KataTestBinary(t *testing.T) string {
	t.Helper()
	return TestBinary(t, "kata-v0.1.0", "-buildvcs=false", "-ldflags", "-X go.kenn.io/kata/internal/version.Version=v0.1.0", "go.kenn.io/kata/cmd/kata")
}

// TestBinary builds a program once and returns its path. Later calls with the
// same name reuse it.
func TestBinary(t *testing.T, name string, args ...string) string {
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

// useSelectedNode puts the Node executable a version manager selects first
// on PATH. The tests run Node under a temporary HOME, where the manager's
// shim can no longer find its own configuration. Without Node on PATH the
// tests that need it skip.
func useSelectedNode() error {
	output, err := exec.CommandContext(context.Background(), "node", "-p", "process.execPath").Output()
	if err != nil {
		return nil
	}
	executable := strings.TrimSpace(string(output))
	if !filepath.IsAbs(executable) {
		return nil
	}
	return os.Setenv("PATH", filepath.Dir(executable)+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// RunTests is clitest.RunTests for a package whose tests start Node
// or a program that TestBinary builds.
func RunTests(m *testing.M) int {
	if err := useSelectedNode(); err != nil {
		fmt.Fprintf(os.Stderr, "select test Node executable: %v\n", err)
		return 1
	}
	code := clitest.RunTests(m)
	if err := cleanupExternalFixtures(); err != nil {
		fmt.Fprintf(os.Stderr, "remove external test fixtures: %v\n", err)
		code = 1
	}
	return code
}
