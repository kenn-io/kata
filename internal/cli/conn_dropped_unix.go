//go:build !windows

package cli

import (
	"errors"
	"syscall"
)

// ConnDroppedErrno reports whether err says that the other side dropped the
// connection.
func ConnDroppedErrno(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
