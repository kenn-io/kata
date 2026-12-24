//go:build windows

package hooks

import (
	"fmt"
	"os"
	"time"
)

func spawnOrphanAndExit(d time.Duration, readyAddr string) {
	fmt.Fprintln(os.Stderr, "spawn-orphan: not supported on windows")
	_ = d
	_ = readyAddr
	os.Exit(0)
}
