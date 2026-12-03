package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/kata/internal/backup"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

// daemonBackupInitialDelay staggers the first full-DB JSONL export briefly
// after workers.Start() so it does not contend with immediate post-startup
// requests. Short configured intervals cap the delay at the interval itself.
const daemonBackupInitialDelay = 5 * time.Second

// daemonBackups runs the daemon's backup schedule and replaces it when the
// configuration changes.
type daemonBackups struct {
	ctx       context.Context // the daemon's lifetime; the controller cancels only children of it
	workers   *daemonWorkerGroup
	store     db.Storage
	storageID string
	logger    *log.Logger
	idle      daemon.IdleForegroundAdmission

	mu        sync.Mutex
	current   config.BackupConfig
	stop      func()
	lease     *daemon.IdleLease
	lastError atomic.Pointer[string]
}

func (b *daemonBackups) Error() string {
	if message := b.lastError.Load(); message != nil {
		return *message
	}
	return ""
}

// Start registers the startup backup schedule, staggering the first snapshot
// briefly after startup so it does not contend with initial requests.
func (b *daemonBackups) Start(cfg config.BackupConfig) error {
	return b.apply(cfg, daemonBackupInitialDelay)
}

// Apply starts the schedule cfg describes in place of the running one. It
// prepares the new schedule first, so an error leaves the running one alone.
// While a schedule is set, the daemon holds an idle lease so an auto-started
// daemon stays up to take the next backup.
func (b *daemonBackups) Apply(cfg config.BackupConfig) error {
	return b.apply(cfg, 0)
}

func (b *daemonBackups) apply(cfg config.BackupConfig, initialDelay time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cfg == b.current {
		return nil
	}
	interval, retain, keep, err := cfg.Durations()
	if err != nil {
		return err
	}
	var schedule *backup.Schedule
	if cfg.Dir != "" {
		var delay time.Duration
		if initialDelay > 0 {
			delay = min(interval, initialDelay)
		}
		schedule, err = backup.New(backup.Settings{
			Dir: cfg.Dir, StorageID: b.storageID, Interval: interval, InitialDelay: delay, Retain: retain, Keep: keep,
			Export: func(ctx context.Context, path string) error {
				err := writeExportOutput(ctx, b.store, path, jsonl.ExportOptions{IncludeDeleted: true})
				if err == nil {
					b.lastError.Store(nil)
				}
				return err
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
	b.current = cfg
	b.lastError.Store(nil)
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
	if !b.workers.Go(func() {
		defer close(done)
		schedule.Run(ctx, backup.SystemClock{}, func(err error) {
			message := err.Error()
			b.lastError.Store(&message)
			b.logger.Printf("scheduled backup: %v", err)
		})
	}) {
		cancel()
		return errors.New("daemon is shutting down before backup scheduling")
	}
	b.stop = func() {
		cancel()
		<-done
	}
	return nil
}
