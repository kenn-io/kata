package commands

import (
	"os"
	"testing"

	"go.kenn.io/kata/internal/cli/clitest"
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
	clitest.PrepareEnvironment()
	if os.Getenv("KATA_STARTUP_FIXTURE") == "1" && len(os.Args) > 1 && os.Args[1] == "daemon" {
		runStartupFixture()
	}
	os.Exit(clitest.RunTests(m))
}
