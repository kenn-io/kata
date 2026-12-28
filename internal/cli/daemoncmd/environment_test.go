package daemoncmd

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

// Existing workspace-hook tests assume no user hook. Isolate the test process
// from the developer's real agent configs; user-hook tests select their own homes
// with t.Setenv. No production behavior or real user config is changed.
// testCommands are the commands that this package's tests run.
func testCommands() []*cobra.Command {
	docbank := &cobra.Command{Use: "docbank"}
	docbank.AddCommand(NewDocbankSetupCmd())
	return []*cobra.Command{NewDaemonCmd(), NewUpdateCmd(), NewHealthCmd(), docbank, cli.NewVersionCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

func TestMain(m *testing.M) {
	realdaemon.PlayProgram(realdaemon.Programs{"kata": kataProgram})
	if os.Getenv("KATA_RESTART_FIXTURE") == "1" && len(os.Args) > 1 && os.Args[1] == "daemon" {
		cli.Main(testCommands)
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
	os.Exit(realdaemon.RunTests(m))
}
