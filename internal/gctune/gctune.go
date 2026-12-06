// Package gctune disables the garbage collector while package initialisers
// run. Kata's dependency graph allocates about 5 MB during init, which
// crosses the runtime's 4 MB first-GC goal and triggers several collections
// of data that is live for the whole process. The importing program must call
// Restore from its main package's init (not main, which test binaries skip),
// or the collector stays off for the life of the process.
package gctune

import (
	"os"
	"runtime"
	"runtime/debug"
	"time"
)

// startupGCPercent raises the GC goal until the first collection so the
// init-time heap (live for the whole process) is not scanned by a GC that
// would run right after Restore on a short-lived CLI invocation. This is a
// GC-tuning lever only; it has no behavioural effect.
const startupGCPercent = 400

var prev = debug.SetGCPercent(-1)

// procs is the scheduler width in effect before init; init runs on a single
// P so the runtime does not wake and spin up idle threads for the short
// goroutines that package initialisers start. This is a scheduler-tuning lever
// only; Restore puts the original width back once the process has outlived
// procsRestoreDelay, so short CLI calls never pay for resizing the scheduler.
var procs = runtime.GOMAXPROCS(1)

const procsRestoreDelay = 20 * time.Millisecond

// restoreProcs puts the scheduler width back. Without a GOMAXPROCS environment
// override it returns to the runtime default, which also re-enables the
// runtime's automatic (CPU-limit-aware) GOMAXPROCS updates that the explicit
// GOMAXPROCS(1) call above turned off.
func restoreProcs() {
	time.AfterFunc(procsRestoreDelay, func() {
		if os.Getenv("GOMAXPROCS") != "" {
			runtime.GOMAXPROCS(procs)
			return
		}
		runtime.SetDefaultGOMAXPROCS()
	})
}

type sentinel struct{ _ [16]byte }

// Restore re-enables the collector. The goal stays loose until the first
// collection finishes, then the percentage in effect before this package was
// initialised is reinstated.
func Restore() {
	restoreProcs()
	if prev < 0 || prev >= startupGCPercent {
		debug.SetGCPercent(prev)
		return
	}
	debug.SetGCPercent(startupGCPercent)
	runtime.AddCleanup(new(sentinel), func(percent int) { debug.SetGCPercent(percent) }, prev)
}
