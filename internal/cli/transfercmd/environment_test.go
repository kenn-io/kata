package transfercmd

import (
	"os"
	"testing"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestMain(m *testing.M) {
	clitest.PrepareEnvironment()
	os.Exit(clitest.RunTests(m))
}
