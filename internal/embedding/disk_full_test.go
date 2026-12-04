package embedding

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

func TestDiskFull(t *testing.T) {
	if !DiskFull(fmt.Errorf("write: %w", syscall.ENOSPC)) {
		t.Fatal("wrapped disk-full error was not recognized")
	}
	if DiskFull(errors.New("other error")) {
		t.Fatal("unrelated error was classified as disk full")
	}
}
