package main

import (
	"os"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

// internal/gctune turns the collector off for package initialisation and
// this package's init turns it back on. Test binaries never call main, so a
// restore placed in main leaves this package's tests without a collector
// until they run out of memory.
func TestPackageInitRestoresTheCollector(t *testing.T) {
	if os.Getenv("GOGC") == "off" {
		t.Skip("GOGC=off keeps the collector off by request")
	}
	p := debug.SetGCPercent(-1)
	debug.SetGCPercent(p)
	assert.Positive(t, p, "GC percent in a kata process after package init")
}
