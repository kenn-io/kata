package setupcmd

import (
	"os"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/cli/guidecmd"
	"go.kenn.io/kata/internal/cli/issuecmd"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

// testCommands are the commands that this package's tests run.
func testCommands() []*cobra.Command {
	return []*cobra.Command{NewInitCmd(), NewAgentHooksCmd(), NewAgentCmd(), NewAttentionHookCmd(), NewAgentContractHookCmd(), guidecmd.NewQuickstartCmd()}
}

func init() {
	clitest.NewRootCmd = func() *cobra.Command { return cli.NewRootCmd(testCommands) }
}

// programCommands are the commands of the kata program that tests start. Agent
// integrations also call inbox and daemon.
func programCommands() []*cobra.Command {
	return append(testCommands(), issuecmd.NewInboxCmd(), daemoncmd.NewDaemonCmd())
}

// kataProgramVersion is the version of the kata program that tests start.
const kataProgramVersion = "v0.1.0"

func TestMain(m *testing.M) {
	realdaemon.PlayProgram(realdaemon.Programs{
		"kata": realdaemon.KataProgram(programCommands, kataProgramVersion, ""),
		// A release with a commit sends telemetry.
		"kata-telemetry-release": realdaemon.KataProgram(programCommands, "v1.2.3", "1234567"),
		"codex":                  realdaemon.CodexProgram,
		"claude":                 realdaemon.CodexProgram,
		"record-kata":            func() { os.Exit(openClawRecordNative(os.Args[1:])) },
	})
	clitest.PrepareEnvironment()
	os.Exit(realdaemon.RunTests(m))
}
