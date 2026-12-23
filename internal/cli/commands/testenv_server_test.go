package commands

import (
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	clitest.NewRootCmd = NewRootCmd
	testenv.NewServer = daemon.NewServer
}
