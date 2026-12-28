//go:build windows

package cli

import (
	"errors"
	"syscall"
)

// ConnDroppedErrno reports whether err says that the other side dropped the
// connection.
func ConnDroppedErrno(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) ||
		errors.Is(err, syscall.WSAECONNABORTED) ||
		errors.Is(err, syscall.ERROR_BROKEN_PIPE)
}
