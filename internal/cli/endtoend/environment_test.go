package endtoend

import (
	"os"
	"testing"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/commands"
)

func init() {
	clitest.NewRootCmd = commands.NewRootCmd
}

func TestMain(m *testing.M) {
	clitest.PrepareEnvironment()
	os.Exit(clitest.RunTests(m))
}
