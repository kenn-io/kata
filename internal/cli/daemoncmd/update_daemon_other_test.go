//go:build !linux

package daemoncmd

import (
	"testing"
)

func watchOpens(_ *testing.T, _ string) func() {
	return func() {}
}
