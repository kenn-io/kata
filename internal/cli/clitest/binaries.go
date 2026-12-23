package clitest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// InstallFakeBD puts a fake bd program first on PATH. It skips the test on
// Windows.
func InstallFakeBD(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake bd is a POSIX shell script; beads-from-live-bd import isn't exercised on Windows")
	}
	bin := t.TempDir()
	path := filepath.Join(bin, "bd")
	script := `#!/bin/sh
set -eu
if [ "$1" = "export" ] && [ "$2" = "--no-memories" ]; then
cat <<'JSONL'
{"id":"b1","title":"Live bead","description":"Body from beads","status":"open","priority":1,"issue_type":"task","owner":"alice","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-01T10:00:00Z","labels":["Needs Review"],"comment_count":1}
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
