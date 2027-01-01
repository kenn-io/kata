package daemoncmd

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

// A scheduled full snapshot restores both projects and soft-deleted issues.
func TestDaemonScheduledBackupRestoresAllProjectsAndDeletedIssues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := clitest.DeploymentHome(t)
		store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "source.db"))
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
			workers := &DaemonWorkerGroup{}
			root := filepath.Join(home, "backups-"+retain)
			backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", logger: log.New(io.Discard, "", 0)}
			err = backups.Start(config.BackupConfig{Dir: root, Interval: "24h", Retain: retain})
			require.NoError(t, err)
			synctest.Wait()
			files, err = filepath.Glob(filepath.Join(root, "012345abcdef", "*.jsonl"))
			require.NoError(t, err)
			require.Empty(t, files, "initial scheduled backup must stagger briefly after startup")
			time.Sleep(daemonBackupInitialDelay)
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
		restored := realdaemon.OpenKataTestDB(t, filepath.Join(home, "restored.db"))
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

// Applying a new schedule replaces the running one, and turning backups off
// lets an auto-started daemon go idle again.
func TestDaemonBackupsApplyReplacesSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := clitest.DeploymentHome(t)
		store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		workers := &DaemonWorkerGroup{}
		idle := httpd.NewIdleController(time.Minute, func() {})
		idle.Start()
		defer idle.Stop()
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", logger: log.New(io.Discard, "", 0), idle: idle}
		count := func(root string) int {
			files, err := filepath.Glob(filepath.Join(root, "012345abcdef", "*.jsonl"))
			require.NoError(t, err)
			return len(files)
		}
		first, second := filepath.Join(home, "first"), filepath.Join(home, "second")

		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "5"}))
		synctest.Wait()
		require.Equal(t, 1, count(first))
		require.Equal(t, httpd.IdleStateForeground, idle.Snapshot().State)

		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "5"}))
		synctest.Wait()
		require.Equal(t, 1, count(first), "an unchanged schedule keeps running without a new backup")
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: first, Interval: "1h", Retain: "6"}))
		synctest.Wait()
		require.Equal(t, 2, count(first), "changing retention starts the replacement schedule")

		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, 3, count(first))
		dest := filepath.Join(first, backups.storageID)
		files, err := filepath.Glob(filepath.Join(dest, "*.jsonl"))
		require.NoError(t, err)
		for _, file := range files {
			require.NoError(t, os.Remove(file))
		}
		require.NoError(t, os.Remove(dest))
		require.NoError(t, os.WriteFile(dest, []byte("blocked"), 0o600))
		time.Sleep(time.Hour)
		synctest.Wait()
		require.NotEmpty(t, backups.Error())
		require.NoError(t, os.Remove(dest))
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Empty(t, backups.Error())
		require.NoError(t, backups.Apply(config.BackupConfig{Dir: second, Interval: "1h", Retain: "5"}))
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		require.Equal(t, 1, count(first), "the replaced schedule stopped")
		require.Equal(t, 3, count(second))

		require.NoError(t, backups.Apply(config.BackupConfig{}))
		require.Equal(t, httpd.IdleStateArmed, idle.Snapshot().State)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Equal(t, 3, count(second))
		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}

// A disconnected backup drive at startup does not stop the daemon from
// starting; the error is reported on the first backup attempt and clears once
// the drive is connected and the next interval succeeds.
func TestDaemonBackupsStartWithUnavailableDirAndRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := clitest.DeploymentHome(t)
		store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "source.db"))
		defer func() { _ = store.Close() }()
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		_, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "available while drive disconnected", Author: "tester"})
		require.NoError(t, err)

		// Simulate an unmounted volume path whose parent cannot be created.
		mount := filepath.Join(home, "Volumes")
		backupDir := filepath.Join(mount, "Backup")
		require.NoError(t, os.WriteFile(mount, []byte("unmounted"), 0o600))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		workers := &DaemonWorkerGroup{}
		backups := &daemonBackups{ctx: ctx, workers: workers, store: store, storageID: "012345abcdef", logger: log.New(io.Discard, "", 0)}

		require.NoError(t, backups.Start(config.BackupConfig{Dir: backupDir, Interval: "1h", Retain: "5"}))
		synctest.Wait()
		require.Empty(t, backups.Error(), "initial backup is staggered after startup")

		time.Sleep(daemonBackupInitialDelay)
		synctest.Wait()
		require.Contains(t, backups.Error(), "backup directory:")

		// Connect the drive and wait for the next scheduled interval.
		require.NoError(t, os.Remove(mount))
		require.NoError(t, os.MkdirAll(backupDir, 0o700))
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Empty(t, backups.Error())

		files, err := filepath.Glob(filepath.Join(backupDir, "012345abcdef", "*.jsonl"))
		require.NoError(t, err)
		require.Len(t, files, 1)

		cancel()
		require.True(t, workers.Wait(t.Context()))
	})
}
