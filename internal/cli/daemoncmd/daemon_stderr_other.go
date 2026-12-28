//go:build !linux && !darwin

package daemoncmd

import (
	"errors"
	"os"
)

func redirectDaemonStderr(_ *os.File) error {
	return errors.New("stderr redirection unsupported")
}
