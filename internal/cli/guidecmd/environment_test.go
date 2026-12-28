package guidecmd

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// testCommands are the commands that this package's tests run. In the kata
// program, setupcmd owns agent-hook and adds the instructions to it.
func testCommands() []*cobra.Command {
	agentHook := &cobra.Command{Use: "agent-hook"}
	agentHook.AddCommand(NewAgentInstructionsCmd())
	return []*cobra.Command{agentHook, NewQuickstartCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

func TestMain(m *testing.M) {
	clitest.PrepareEnvironment()
	os.Exit(clitest.RunTests(m))
}
