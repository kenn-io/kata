//go:build !linux && !darwin

package commands

import (
	"errors"
	"os"
)

func redirectDaemonStderr(_ *os.File) error {
	return errors.New("stderr redirection unsupported")
}
