package clitest

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/version"
)

// PrepareEnvironment sets a fixed version and clears the settings of an
// agent or a person that runs the tests.
func PrepareEnvironment() {
	version.Version = "v1.2.3"
	version.Commit = "1234567"
	for _, key := range []string{
		"CI", "DO_NOT_TRACK", "TELEMETRY_ENABLED", "KATA_TELEMETRY_ENABLED", "KATA_CLOSE_TRANSCRIPT_ENABLED", "OMPCODE", "KATA_AGENT_LINE_WIDTH", "KATA_AGENT_INDEX_THRESHOLD", "KATA_TEAMMATE", hooks.HookVersionEnv, "KATA_TRANSCRIPT_AGENT", "KATA_TRANSCRIPT_SESSION_ID",
		"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "PI_SESSION_ID",
	} {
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

// RunTests runs the tests of a command package with its own agent homes and
// returns the exit code.
func RunTests(m *testing.M) int {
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
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintf(os.Stderr, "remove test Codex home: %v\n", err)
		code = 1
	}
	return code
}
