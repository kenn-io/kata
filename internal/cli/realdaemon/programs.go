package realdaemon

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/version"
)

// Programs are the programs that a test program can play, by file name. A test
// that must start another process starts this test program under one of these
// names, so that no test compiles anything.
type Programs map[string]func()

// PlayProgram runs the program that this process was started as, and exits. It
// returns when the process is a normal test run. Call it first in TestMain.
func PlayProgram(programs Programs) {
	if main := programs[strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")]; main != nil {
		main()
		os.Exit(0)
	}
}

// KataProgram is the kata program at a version, with the commands that build
// returns. Without a commit it sends no telemetry.
func KataProgram(build func() []*cobra.Command, kataVersion, commit string) func() {
	return func() {
		version.Version, version.Commit = kataVersion, commit
		cli.Main(build)
	}
}

// InstallProgram puts this test program at path, so that it plays the program
// that has the name of the file. It returns the path, with the extension that
// Windows needs.
func InstallProgram(t *testing.T, path string) string {
	t.Helper()
	if runtime.GOOS == "windows" && filepath.Ext(path) != ".exe" {
		path += ".exe"
	}
	source, err := os.Executable()
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		// Windows cannot delete a link to a program that still runs, so link to a copy.
		source = sharedCopy(t, source)
	}
	if err := os.Remove(path); !os.IsNotExist(err) { //nolint:gosec // G703: path is a test-owned program.
		require.NoError(t, err)
	}
	if os.Link(source, path) != nil {
		copyProgram(t, source, path)
	}
	return path
}

// Program installs this test program under name in a new folder.
func Program(t *testing.T, name string) string {
	t.Helper()
	return InstallProgram(t, filepath.Join(t.TempDir(), name))
}

// shared is the copy of this test program that Windows links to.
var shared struct {
	sync.Mutex
	path string
}

func sharedCopy(t *testing.T, source string) string {
	t.Helper()
	shared.Lock()
	defer shared.Unlock()
	if shared.path == "" {
		dir, err := os.MkdirTemp("", "kata-test-program-")
		require.NoError(t, err)
		shared.path = filepath.Join(dir, "test-program.exe")
		copyProgram(t, source, shared.path)
	}
	return shared.path
}

func removeSharedCopy() error {
	if shared.path == "" {
		return nil
	}
	return os.RemoveAll(filepath.Dir(shared.path))
}

func copyProgram(t *testing.T, source, target string) {
	t.Helper()
	from, err := os.Open(source) //nolint:gosec // G304: source is this test program or its copy.
	require.NoError(t, err)
	defer func() { require.NoError(t, from.Close()) }()
	to, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700) //nolint:gosec // G302: a program must be executable.
	require.NoError(t, err)
	_, err = io.Copy(to, from)
	require.NoError(t, err)
	require.NoError(t, to.Close())
}
