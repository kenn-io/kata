package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"go.kenn.io/kata/internal/backup"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

// daemonBackupInitialDelay staggers the first full-DB JSONL export briefly
// after workers.Start() so it does not contend with immediate post-startup
// requests. Short configured intervals cap the delay at the interval itself.
const daemonBackupInitialDelay = 5 * time.Second

func startDaemonBackups(
	ctx context.Context, workers *daemonWorkerGroup, store db.Storage,
	cfg config.BackupConfig, storageID string, logger *log.Logger,
) error {
	interval, retain, keep, err := cfg.Durations()
	if err != nil {
		return err
	}
	if cfg.Dir == "" {
		return nil
	}
	schedule, err := backup.New(backup.Settings{
		Dir: cfg.Dir, StorageID: storageID, Interval: interval, InitialDelay: min(interval, daemonBackupInitialDelay), Retain: retain, Keep: keep,
		Export: func(ctx context.Context, path string) error {
			return writeExportOutput(ctx, store, path, jsonl.ExportOptions{IncludeDeleted: true})
		},
	})
	if err != nil {
		return err
	}
	if !workers.Go(func() {
		schedule.Run(ctx, backup.SystemClock{}, func(err error) { logger.Printf("scheduled backup: %v", err) })
	}) {
		return fmt.Errorf("daemon is shutting down before backup scheduling")
	}
	return nil
}
