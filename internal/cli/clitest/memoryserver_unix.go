//go:build !windows

package clitest

import (
	"syscall"
)

const errRefused = syscall.ECONNREFUSED
