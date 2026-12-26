//go:build !darwin || !cgo

package reminderssync

import "errors"

// nativeCall is unavailable in official non-cgo and non-macOS builds.
func nativeCall(string, string, string, string, string, bool) ([]byte, error) {
	return nil, errors.New("native_build_required")
}
