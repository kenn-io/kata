package embedding

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestDiskFullWindows(t *testing.T) {
	for _, err := range []error{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL} {
		if !DiskFull(fmt.Errorf("write: %w", err)) {
			t.Fatalf("disk-full error %v was not recognized", err)
		}
	}
}
