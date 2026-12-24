//go:build !linux

package commands

import "testing"

func watchOpens(_ *testing.T, _ string) func() {
	return func() {}
}
