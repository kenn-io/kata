package main

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/safefileio"
)

// A scheduled full snapshot restores both projects and soft-deleted issues.
func TestDaemonScheduledBackupRestoresAllProjectsAndDeletedIssues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := deploymentHome(t)
		store := openKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		var originals []db.Issue
		for _, name := range []string{"first-project", "second-project"} {
			project, err := store.CreateProject(t.Context(), name)
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "restore this issue", Author: "tester"})
			require.NoError(t, err)
			originals = append(originals, issue)
		}
		_, _, _, err := store.SoftDeleteIssue(t.Context(), originals[1].ID, "tester", "")
		require.NoError(t, err)
		var files []string
		for _, retain := range []string{"720h", "2"} {
			ctx, cancel := context.WithCancel(t.Context())
			workers := &daemonWorkerGroup{}
			root := filepath.Join(home, "backups-"+retain)
			backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", runtimeDir: home, logger: log.New(io.Discard, "", 0)}
			err = backups.Apply(config.BackupConfig{Dir: root, Interval: "24h", Retain: retain})
			require.NoError(t, err)
			synctest.Wait()
			files, err = filepath.Glob(filepath.Join(root, "012345abcdef", "*.jsonl"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			cancel()
			joinCtx, joinCancel := context.WithTimeout(t.Context(), 5*time.Second)
			require.True(t, workers.Wait(joinCtx))
			joinCancel()
		}
		file, err := os.Open(files[0])
		require.NoError(t, err)
		defer func() { _ = file.Close() }()
		if runtime.GOOS != "windows" {
			info, err := file.Stat()
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		restored := openKataTestDB(t, filepath.Join(home, "restored.db"))
		defer func() { _ = restored.Close() }()
		require.NoError(t, jsonl.Import(t.Context(), file, restored))
		projects, err := restored.ListProjects(t.Context())
		require.NoError(t, err)
		require.Len(t, projects, 2)
		for _, original := range originals {
			got, err := restored.IssueByID(t.Context(), original.ID)
			require.NoError(t, err)
			require.Equal(t, original.UID, got.UID)
			require.Equal(t, original.Title, got.Title)
		}
		deleted, err := restored.IssueByID(t.Context(), originals[1].ID)
		require.NoError(t, err)
		require.NotNil(t, deleted.DeletedAt)
	})
}

func TestDaemonSettingsReportsBackupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := deploymentHome(t)
		store := openKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		workers := &daemonWorkerGroup{}
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", runtimeDir: home, logger: log.New(io.Discard, "", 0)}
		cfg := config.BackupConfig{Dir: filepath.Join(home, "missing"), Interval: "1h", Retain: "3"}
		require.NoError(t, atomicfile.WriteFile(filepath.Join(home, "backup-destination"), []byte(strconv.Quote(filepath.Join(cfg.Dir, backups.storageID))+"\n"), atomicfile.WithPrivate()))
		settings := newDaemonSettings(config.DaemonConfig{Backup: cfg}, backups.storageID, backups.Apply)
		settings.backupError = backups.Error
		require.NoError(t, backups.Apply(cfg))
		synctest.Wait()
		status, err := settings.Status(t.Context())
		require.NoError(t, err)
		require.NotEmpty(t, status.Backup.Error)
		require.NoError(t, safefileio.EnsurePrivateDir(filepath.Join(cfg.Dir, "012345abcdef")))
		time.Sleep(time.Hour)
		synctest.Wait()
		status, err = settings.Status(t.Context())
		require.NoError(t, err)
		require.Empty(t, status.Backup.Error)
		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}

// Applying a new schedule replaces the running one, and turning backups off
// lets an auto-started daemon go idle again.
func TestDaemonBackupsApplyReplacesSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := deploymentHome(t)
		store := openKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		workers := &daemonWorkerGroup{}
		idle := daemon.NewIdleController(time.Minute, func() {})
		idle.Start()
		defer idle.Stop()
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", runtimeDir: home, logger: log.New(io.Discard, "", 0), idle: idle}
		count := func(root string) int {
			files, err := filepath.Glob(filepath.Join(root, "012345abcdef", "*.jsonl"))
			require.NoError(t, err)
			return len(files)
		}
		first, second := filepath.Join(home, "first"), filepath.Join(home, "second")
		require.NoError(t, safefileio.EnsurePrivateDir(filepath.Join(first, "012345abcdef")))
		require.NoError(t, safefileio.EnsurePrivateDir(filepath.Join(second, "012345abcdef")))

		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "5"}))
		synctest.Wait()
		require.Equal(t, 1, count(first))
		require.Equal(t, daemon.IdleStateForeground, idle.Snapshot().State)

		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "5"}))
		synctest.Wait()
		require.Equal(t, 1, count(first), "an unchanged schedule keeps running without a new backup")
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "6"}))
		synctest.Wait()
		require.Equal(t, 2, count(first), "changing retention starts the replacement schedule")

		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, 3, count(first))
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: second, Interval: "1h", Retain: "5"}))
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		require.Equal(t, 3, count(first), "the replaced schedule stopped")
		require.Equal(t, 3, count(second))

		require.NoError(t, backups.Apply(config.BackupConfig{}))
		require.Equal(t, daemon.IdleStateArmed, idle.Snapshot().State)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Equal(t, 3, count(second))
		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}

func TestBackupDestinationEstablishment(t *testing.T) {
	home := deploymentHome(t)
	runtimeDir := filepath.Join(home, "runtime")
	require.NoError(t, os.MkdirAll(runtimeDir, 0o700))
	dest := filepath.Join(home, "backups", "012345abcdef")
	require.NoError(t, prepareBackupDestination(runtimeDir, dest, "012345abcdef"))
	require.NoError(t, os.Remove(dest))
	require.Error(t, prepareBackupDestination(runtimeDir, dest, "012345abcdef"))
	require.NoError(t, safefileio.EnsurePrivateDir(dest))
	require.NoError(t, prepareBackupDestination(runtimeDir, dest, "012345abcdef"))
}

func TestDaemonBackupRetriesFirstDestinationCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := deploymentHome(t)
		store := openKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		root := filepath.Join(home, "backups")
		require.NoError(t, os.WriteFile(root, []byte("block"), 0o600))
		ctx, cancel := context.WithCancel(t.Context())
		workers := &daemonWorkerGroup{}
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", runtimeDir: home, logger: log.New(io.Discard, "", 0)}
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: root, Interval: "1h", Retain: "3"}))
		synctest.Wait()
		require.NotEmpty(t, backups.Error())
		require.NoError(t, os.Remove(root))
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Empty(t, backups.Error())
		files, err := filepath.Glob(filepath.Join(root, backups.storageID, "*.jsonl"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}

func TestDaemonBackupAcceptsRelativeDirectory(t *testing.T) {
	home := deploymentHome(t)
	t.Chdir(home)
	synctest.Test(t, func(t *testing.T) {
		store := openKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		workers := &daemonWorkerGroup{}
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", runtimeDir: home, logger: log.New(io.Discard, "", 0)}
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: "backups", Interval: "1h", Retain: "3"}))
		synctest.Wait()
		require.Empty(t, backups.Error())
		files, err := filepath.Glob(filepath.Join(home, "backups", backups.storageID, "*.jsonl"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}
