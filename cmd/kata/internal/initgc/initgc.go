// Package initgc pauses Go's garbage collector while cmd/kata initializes its
// imported packages and keeps a soft initial memory ceiling for short-lived
// CLI calls. Long-running subcommands and any command that crosses the initial
// ceiling restore the runtime's default GC settings.
package initgc

import (
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
)

// initialSoftMemoryLimit bounds short-lived CLI invocations while keeping GC
// out of the startup path. Crossing it triggers a collection whose cleanup
// restores the original GOGC and removes the temporary limit.
const initialSoftMemoryLimit = 64 << 20

var (
	previousGCPercent int
	overridden        bool
	finishOnce        sync.Once
	restoreOnce       sync.Once
)

func init() {
	if !shouldManageGC(os.LookupEnv) {
		return
	}
	previousGCPercent = debug.SetGCPercent(-1)
	overridden = true
}

func shouldManageGC(lookupEnv func(string) (string, bool)) bool {
	if _, ok := lookupEnv("GOGC"); ok {
		return false
	}
	if _, ok := lookupEnv("GOMEMLIMIT"); ok {
		return false
	}
	return true
}

// FinishInit installs the temporary soft memory ceiling after package
// initialization finishes and arms a one-shot cleanup to restore default GC on
// the first collection.
func FinishInit() {
	if !overridden {
		return
	}
	finishOnce.Do(func() {
		debug.SetMemoryLimit(initialSoftMemoryLimit)
		armRestoreOnFirstGC()
	})
}

// armRestoreOnFirstGC allocates a non-tiny unreachable sentinel so the first
// collection removes the temporary memory ceiling and restores previousGCPercent.
func armRestoreOnFirstGC() {
	type sentinel struct {
		_ *byte
		_ [64]byte
	}
	runtime.AddCleanup(new(sentinel), func(_ struct{}) {
		Restore()
	}, struct{}{})
}

// Restore returns Go's GC target and memory limit to their original values.
// Long-running subcommands call it before entering their main loop.
func Restore() {
	if !overridden {
		return
	}
	restoreOnce.Do(func() {
		debug.SetMemoryLimit(math.MaxInt64)
		debug.SetGCPercent(previousGCPercent)
	})
}
