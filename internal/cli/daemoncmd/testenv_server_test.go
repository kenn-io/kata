package daemoncmd_test

import (
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/commands"
	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	daemoncmd.RunKata = commands.Main
	clitest.NewRootCmd = commands.NewRootCmd
	testenv.NewServer = daemon.NewServer
}
