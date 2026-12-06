package embedding

import (
	"errors"
	"syscall"
)

// DiskFull reports whether an error indicates that storage is full.
func DiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || platformDiskFull(err)
}
