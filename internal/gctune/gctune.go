// Package gctune turns the garbage collector off from its own package init
// until the importing program's main package initialises. Kata's dependency
// graph allocates about 5 MB during init, which crosses the runtime's 4 MB
// first-GC goal and triggers collections of data that is live for the whole
// process. Packages whose import paths sort before this one (and that do not
// depend on it) may initialise first, with the collector still on.
//
// The importing program must call Restore from its main package's init (not
// main, which test binaries skip), or the collector stays off for the life of
// the process.
package gctune

import (
	"runtime"
	"runtime/debug"
)

// startupGCPercent loosens the GC goal until the first collection to at least
// 16 MB (four times the runtime's 4 MB minimum), so a typical short CLI call
// never scans its init-time heap. It changes no behaviour, only when
// collections run.
const startupGCPercent = 400

var prev = debug.SetGCPercent(-1)

// sentinel carries the cleanup that reinstates the percent. It must stay at
// least 16 bytes: smaller pointer-free objects share tiny-allocator blocks,
// which can stay reachable, so their cleanups may never run.
type sentinel struct{ _ [16]byte }

// Restore re-enables the collector. The goal stays loose until the first
// collection, then the percentage in effect before this package initialised
// (GOGC, or 100) is reinstated. GOGC=off and values at or above the startup
// goal apply at once.
func Restore() {
	if prev < 0 || prev >= startupGCPercent {
		debug.SetGCPercent(prev)
		return
	}
	debug.SetGCPercent(startupGCPercent)
	runtime.AddCleanup(new(sentinel), func(percent int) { debug.SetGCPercent(percent) }, prev)
}
