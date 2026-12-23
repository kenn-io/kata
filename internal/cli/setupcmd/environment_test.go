package setupcmd

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

// testCommands are the commands that this package's tests run.
func testCommands() []*cobra.Command {
	return []*cobra.Command{NewInitCmd(), NewAgentHooksCmd(), NewAgentCmd(), NewAttentionHookCmd(), NewAgentContractHookCmd(), NewQuickstartCmd(), NewDoctorCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

func TestMain(m *testing.M) {
	clitest.PrepareEnvironment()
	os.Exit(realdaemon.RunTests(m))
}
