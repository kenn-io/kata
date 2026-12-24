package commands

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/version"
)

// Existing workspace-hook tests assume no user hook. Isolate the test process
// from the developer's real agent configs; user-hook tests select their own homes
// with t.Setenv. No production behavior or real user config is changed.
func TestMain(m *testing.M) {
	if os.Getenv("KATA_RESTART_FIXTURE") == "1" && len(os.Args) > 1 && os.Args[1] == "daemon" {
		Main()
		return
	}
	if os.Getenv("KATA_TEST_CLI_PANIC") != "" {
		runCLIPanicFixture()
		return
	}
	prepareTestEnvironment()
	if os.Getenv("KATA_STARTUP_FIXTURE") == "1" && len(os.Args) > 1 && os.Args[1] == "daemon" {
		runStartupFixture()
	}
	os.Exit(runTests(m))
}

// prepareTestEnvironment sets a fixed version and clears the settings of an
// agent or a person that runs the tests.
func prepareTestEnvironment() {
	version.Version = "v1.2.3"
	version.Commit = "1234567"
	for _, key := range []string{"CI", "DO_NOT_TRACK", "TELEMETRY_ENABLED", "KATA_TELEMETRY_ENABLED", "KATA_CLOSE_TRANSCRIPT_ENABLED", "OMPCODE", "KATA_AGENT_LINE_WIDTH", "KATA_AGENT_INDEX_THRESHOLD"} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := os.Setenv("TELEMETRY_ENABLED", "1"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runTests runs the tests of a command package with its own agent homes and
// returns the exit code.
func runTests(m *testing.M) int {
	flag.Parse()
	if runtime.GOOS == "windows" {
		// Allow the Windows daemon lifecycle tests 15m, including local runs.
		if timeout := flag.Lookup("test.timeout"); timeout != nil && timeout.Value.String() == "10m0s" {
			if err := flag.Set("test.timeout", "15m"); err != nil {
				fmt.Fprintf(os.Stderr, "extend Windows test timeout: %v\n", err)
				return 1
			}
		}
	}
	if err := useSelectedNode(); err != nil {
		fmt.Fprintf(os.Stderr, "select test Node executable: %v\n", err)
		return 1
	}
	home, err := os.MkdirTemp("", "kata-test-codex-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test Codex home: %v\n", err)
		return 1
	}
	if err := os.Setenv("CODEX_HOME", home); err != nil {
		fmt.Fprintf(os.Stderr, "set test Codex home: %v\n", err)
		_ = os.RemoveAll(home)
		return 1
	}
	if err := os.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude")); err != nil {
		fmt.Fprintf(os.Stderr, "set test Claude config: %v\n", err)
		_ = os.RemoveAll(home)
		return 1
	}
	code := testfix.RunIsolated(m)
	if err := cleanupExternalFixtures(); err != nil {
		fmt.Fprintf(os.Stderr, "remove external test fixtures: %v\n", err)
		code = 1
	}
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintf(os.Stderr, "remove test Codex home: %v\n", err)
		code = 1
	}
	return code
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
