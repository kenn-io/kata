package fedcmd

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
	return []*cobra.Command{NewConnectorCmd(), NewBridgeCmd(), NewFederationCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

func TestMain(m *testing.M) {
	realdaemon.PlayProgram(realdaemon.Programs{
		"kata":           realdaemon.KataProgram(testCommands, "v0.1.0", ""),
		"leave-provider": leaveProviderProgram,
	})
	clitest.PrepareEnvironment()
	os.Exit(realdaemon.RunTests(m))
}
