package commands

import (
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	clitest.NewRootCmd = newRootCmd
	testenv.NewServer = daemon.NewServer
}
