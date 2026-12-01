package main

import (
	"context"
	"errors"
	"log"
	"sync"

	"go.kenn.io/kata/internal/backup"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

// daemonBackups runs the daemon's backup schedule and replaces it when the
// configuration changes.
type daemonBackups struct {
	ctx       context.Context // the daemon's lifetime; the controller cancels only children of it
	workers   *daemonWorkerGroup
	store     db.Storage
	storageID string
	logger    *log.Logger
	idle      daemon.IdleForegroundAdmission
	clock     backup.Clock

	mu      sync.Mutex
	applied bool
	current config.BackupConfig
	stop    func()
	lease   *daemon.IdleLease
}

// Apply starts the schedule cfg describes in place of the running one. It
// prepares the new schedule first, so an error leaves the running one alone.
// While a schedule is set, the daemon holds an idle lease so an auto-started
// daemon stays up to take the next backup.
func (b *daemonBackups) Apply(cfg config.BackupConfig) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.applied && cfg == b.current {
		return nil
	}
	interval, retain, keep, err := cfg.Durations()
	if err != nil {
		return err
	}
	var schedule *backup.Schedule
	if cfg.Dir != "" {
		schedule, err = backup.New(backup.Settings{
			Dir: cfg.Dir, StorageID: b.storageID, Interval: interval, Retain: retain, Keep: keep,
			Export: func(ctx context.Context, path string) error {
				return writeExportOutput(ctx, b.store, path, jsonl.ExportOptions{IncludeDeleted: true})
			},
		})
		if err != nil {
			return err
		}
	}
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
	b.applied, b.current = true, cfg
	if schedule == nil {
		b.lease.Release()
		b.lease = nil
		return nil
	}
	if b.lease == nil && b.idle != nil {
		b.lease, _ = b.idle.TryForeground()
	}
	ctx, cancel := context.WithCancel(b.ctx)
	done := make(chan struct{})
	clock := b.clock
	if clock == nil {
		clock = backup.SystemClock{}
	}
	if !b.workers.Go(func() {
		defer close(done)
		schedule.Run(ctx, clock, func(err error) { b.logger.Printf("scheduled backup: %v", err) })
	}) {
		cancel()
		return errors.New("daemon is shutting down before backup scheduling")
	}
	b.stop = func() {
		cancel()
		// A runner deferred until startup finishes never starts once the daemon stops.
		select {
		case <-done:
		case <-b.ctx.Done():
		}
	}
	return nil
}
