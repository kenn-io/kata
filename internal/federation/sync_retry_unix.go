//go:build !windows

package federation

import "syscall"

const (
	connRefused = syscall.ECONNREFUSED
	connReset   = syscall.ECONNRESET
)
