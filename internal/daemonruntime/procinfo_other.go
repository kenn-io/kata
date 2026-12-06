//go:build !linux && !darwin && !windows

package daemonruntime

import "errors"

// ProcessCreateTimeMillis returns the process start time as Unix milliseconds.
func ProcessCreateTimeMillis(int) (int64, error) {
	return 0, errors.ErrUnsupported
}

// ProcessNameAndPPID returns the process short name and parent PID.
func ProcessNameAndPPID(int) (string, int, error) {
	return "", 0, errors.ErrUnsupported
}
