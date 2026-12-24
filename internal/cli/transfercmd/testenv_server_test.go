package transfercmd_test

import (
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/commands"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	clitest.NewRootCmd = commands.NewRootCmd
	testenv.NewServer = daemon.NewServer
}
