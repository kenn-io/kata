package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/hooks"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

func visitPeerDaemons(home string, visit func(*daemonruntime.Namespace, kitdaemon.RuntimeRecord) error) error {
	entries, err := os.ReadDir(filepath.Join(home, "runtime"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		ns, err := daemonruntime.NewNamespaceForHome(home, entry.Name())
		if err != nil || safefileio.ValidatePrivateDir(ns.DataDir) != nil {
			continue
		}
		records, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).List()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, record := range records {
			if record.PID == os.Getpid() || !daemonruntime.RuntimeProcessAlive(record) {
				continue
			}
			if err := visit(ns, record); err != nil {
				failures = append(failures, fmt.Errorf("daemon pid %d: %w", record.PID, err))
			}
		}
	}
	return errors.Join(failures...)
}

func reloadPeerDaemons(home string) error {
	return visitPeerDaemons(home, func(ns *daemonruntime.Namespace, record kitdaemon.RuntimeRecord) error {
		return daemonruntime.SignalDaemonReload(record, ns.DBHash)
	})
}

func preparePeerBackups(home, dir string, create bool) error {
	return visitPeerDaemons(home, func(ns *daemonruntime.Namespace, _ kitdaemon.RuntimeRecord) error {
		return checkBackupFolder(filepath.Join(dir, ns.DBHash), create)
	})
}

// reloadable is the small surface runReloadLoop needs from the
// dispatcher. Defined as an interface so tests can inject recorders
// without spinning up a real dispatcher + worker pool.
type reloadable interface {
	CurrentConfig() hooks.Config
	Reload(hooks.LoadedConfig)
}

// loopLogger is the printf-only logger interface used by runReloadLoop.
// *log.Logger satisfies this naturally.
type loopLogger interface {
	Printf(format string, args ...any)
}

// runReloadLoop blocks until ctx is done, calling LoadReload + Reload
// each time a signal arrives on sigs. Errors are logged; the previous
// snapshot is kept on parse failure (the dispatcher is never told to
// reload a config it can't apply).
func runReloadLoop(
	ctx context.Context,
	sigs <-chan os.Signal,
	configPath string,
	disp reloadable,
	lg loopLogger,
	onReload ...func(),
) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-sigs:
			for _, reload := range onReload {
				reload()
			}
			loaded, err := hooks.LoadReload(configPath, disp.CurrentConfig())
			if err != nil {
				lg.Printf("hooks reload failed: %v (keeping previous config)", err)
				continue
			}
			disp.Reload(loaded)
		}
	}
}
