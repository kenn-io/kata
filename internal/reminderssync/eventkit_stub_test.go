//go:build !darwin || !cgo

package reminderssync

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeCallUnavailableOutsideDarwinCgo(t *testing.T) {
	_, err := nativeCall("lists", "", "", "", "", false)
	require.EqualError(t, err, "native_build_required")
}
