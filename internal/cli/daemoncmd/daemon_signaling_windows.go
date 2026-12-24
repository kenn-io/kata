//go:build windows

package daemoncmd

import (
	"context"
	"os"

	"golang.org/x/sys/windows"

	"go.kenn.io/kata/internal/daemonruntime"
)

// Windows has no SIGTERM/SIGHUP that can be sent across processes the way
// Unix uses them. We instead expose two manual-reset named events per
// running daemon:
//
//	Local\kata-stop-<dbhash>-<pid>     — set by `kata daemon stop`
//	Local\kata-reload-<dbhash>-<pid>   — set by `kata daemon reload`
//	Local\kata-restart-<dbhash>-<pid>  — set by `kata update`
//
// The daemon creates the events at startup, waits on them in goroutines,
// and translates a fire into ctx cancel (stop) or a synthetic signal fed
// to the reload loop or restart watcher.

// installStopWatcher creates the stop event for this daemon process and
// spawns a goroutine that waits on it. When the event fires (and we are
// not already cleaning up) it cancels the daemon's context.
func installStopWatcher(dbhash string, cancel context.CancelFunc) daemonPlatformCleanup {
	namePtr, err := windows.UTF16PtrFromString(daemonruntime.StopEventName(dbhash, os.Getpid()))
	if err != nil {
		return func(context.Context) bool { return true }
	}
	h, err := windows.CreateEvent(nil, 1, 0, namePtr) // manual reset, not signaled
	if err != nil {
		return func(context.Context) bool { return true }
	}
	closing := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = windows.WaitForSingleObject(h, windows.INFINITE)
		select {
		case <-closing:
			return
		default:
			cancel()
		}
	}()
	return func(ctx context.Context) bool {
		close(closing)
		_ = windows.SetEvent(h) // unblock the waiter so it can observe `closing`
		select {
		case <-done:
			_ = windows.CloseHandle(h)
			return true
		case <-ctx.Done():
			return false
		}
	}
}

type syntheticSignal string

func (s syntheticSignal) String() string { return string(s) }
func (syntheticSignal) Signal()          {}

// installReloadSource creates the reload event and pumps a private synthetic
// signal onto the returned channel each time it fires, so the existing
// runReloadLoop machinery works unchanged.
func installReloadSource(ctx context.Context, dbhash string) (<-chan os.Signal, daemonPlatformCleanup) {
	return installNamedEventSource(ctx, daemonruntime.ReloadEventName(dbhash, os.Getpid()), syntheticSignal("reload"))
}

// installRestartSource creates the restart event set by `kata update`.
func installRestartSource(ctx context.Context, dbhash string) (<-chan os.Signal, daemonPlatformCleanup) {
	return installNamedEventSource(ctx, daemonruntime.RestartEventName(dbhash, os.Getpid()), syntheticSignal("restart"))
}

// installNamedEventSource creates a manual-reset named event and pumps sig
// onto the returned channel each time the event fires.
func installNamedEventSource(ctx context.Context, name string, sig os.Signal) (<-chan os.Signal, daemonPlatformCleanup) {
	sigs := make(chan os.Signal, 1)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return sigs, func(context.Context) bool { return true }
	}
	h, err := windows.CreateEvent(nil, 1, 0, namePtr)
	if err != nil {
		return sigs, func(context.Context) bool { return true }
	}
	closing := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, werr := windows.WaitForSingleObject(h, windows.INFINITE)
			select {
			case <-closing:
				return
			case <-ctx.Done():
				return
			default:
			}
			if werr != nil {
				return
			}
			_ = windows.ResetEvent(h)
			select {
			case sigs <- sig:
			default:
			}
		}
	}()
	return sigs, func(cleanupCtx context.Context) bool {
		close(closing)
		_ = windows.SetEvent(h)
		select {
		case <-done:
			_ = windows.CloseHandle(h)
			return true
		case <-cleanupCtx.Done():
			return false
		}
	}
}
