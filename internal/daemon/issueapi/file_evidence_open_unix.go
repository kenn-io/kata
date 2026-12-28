//go:build unix

package issueapi

import (
	"errors"
	"os"
	"syscall"
)

// openLocalFile opens a file within root without blocking on FIFOs or following
// a final-segment symlink.
func openLocalFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

func isInvalidLocalFileErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.EXDEV) || errors.Is(err, os.ErrInvalid)
}
