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

// kataProgramVersion is the version of the kata program that tests start.
const kataProgramVersion = "v0.1.0"

func TestMain(m *testing.M) {
	realdaemon.PlayProgram(realdaemon.Programs{
		"kata": realdaemon.KataProgram(testCommands, kataProgramVersion, ""),
		// A release with a commit sends telemetry.
		"kata-telemetry-release": realdaemon.KataProgram(testCommands, "v1.2.3", "1234567"),
		"codex":                  codexProgram,
		"claude":                 codexProgram,
		"record-kata":            func() { os.Exit(openClawRecordNative(os.Args[1:])) },
	})
	clitest.PrepareEnvironment()
	os.Exit(realdaemon.RunTests(m))
}
