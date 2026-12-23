// Package clitest runs kata commands inside a test and reads their output.
package clitest

import (
	"github.com/spf13/cobra"
)

// NewRootCmd builds the command that this package runs. Each test package sets
// it in an init function, to a root with the commands under test.
var NewRootCmd = func() *cobra.Command {
	panic("realdaemon.NewRootCmd is not set: assign it in an init function of this test package")
}
