package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	tick  chan time.Time
	armed chan struct{}
	waits chan time.Duration
}

func (f *fakeClock) Now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *fakeClock) After(d time.Duration) <-chan time.Time {
	if f.waits != nil {
		select {
		case f.waits <- d:
		default:
		}
	}
	f.armed <- struct{}{}
	return f.tick
}
func (f *fakeClock) advance(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-f.armed:
	case <-time.After(5 * time.Second):
		t.Fatal("schedule did not arm interval")
	}
	f.mu.Lock()
	f.now = f.now.Add(d)
	now := f.now
	f.mu.Unlock()
	f.tick <- now
}
func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC), tick: make(chan time.Time), armed: make(chan struct{}, 1)}
}

func TestScheduleIntervalWithClockChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		jumps []time.Duration
	}{
		{"forward", []time.Duration{24 * time.Hour}},
		{"backward", []time.Duration{-24*time.Hour + time.Minute, 24*time.Hour - time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			clock.waits = make(chan time.Duration, 2)
			exports := make(chan struct{}, 2)
			s, err := New(Settings{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: 24 * time.Hour, Keep: 2, Export: func(context.Context, string) error { exports <- struct{}{}; return nil }})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() { s.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()
			receive(t, exports)
			require.Equal(t, time.Minute, receive(t, clock.waits))
			for _, jump := range tc.jumps {
				clock.advance(t, jump)
			}
			receive(t, exports)
			cancel()
			receive(t, done)
		})
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for backup")
		var zero T
		return zero
	}
}

// Contract: immediate consistent export, serial intervals, retention scoped to
// this database's owned regular files, and cancellation stops future exports.
func TestScheduleIntervalsRetentionAndIsolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retain time.Duration
		keep   int
	}{
		{name: "duration", retain: 24 * time.Hour},
		{name: "count", keep: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			own := filepath.Join(root, "012345abcdef")
			other := filepath.Join(root, "fedcba543210")
			require.NoError(t, os.MkdirAll(own, 0o700))
			old := "kata-backup-20260901T000000.000000000Z-abcdef.jsonl"
			require.NoError(t, os.WriteFile(filepath.Join(own, old), []byte("old"), 0o600))
			link := filepath.Join(own, "kata-backup-20260901T000000.000000000Z-123456.jsonl")
			linkCreated := false
			if tc.retain > 0 {
				require.NoError(t, os.MkdirAll(other, 0o700))
				for _, path := range []string{filepath.Join(other, old), filepath.Join(own, "notes.jsonl")} {
					require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
				}
				linkCreated = os.Symlink(filepath.Join(other, old), link) == nil
			}
			newer := filepath.Join(own, "kata-backup-20261002T000000.000000000Z-abcdef.jsonl")
			if tc.keep > 0 {
				require.NoError(t, os.WriteFile(newer, []byte("old"), 0o600))
			}
			exports := make(chan string, 4)
			schedule, err := New(Settings{Dir: root, StorageID: "012345abcdef", Interval: time.Hour, Retain: tc.retain, Keep: tc.keep, Export: func(_ context.Context, path string) error {
				require.NoError(t, os.WriteFile(path, []byte("snapshot"), 0o600))
				exports <- path
				return nil
			}})
			require.NoError(t, err)
			clock := newFakeClock()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() { schedule.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()
			first := receive(t, exports)
			if tc.keep > 0 {
				receive(t, clock.armed)
				_, err := os.Stat(filepath.Join(own, old))
				require.True(t, os.IsNotExist(err))
				_, err = os.Stat(newer)
				require.NoError(t, err)
				_, err = os.Stat(first)
				require.NoError(t, err)
				cancel()
				receive(t, done)
				return
			}
			clock.advance(t, time.Hour)
			second := receive(t, exports)
			require.NotEqual(t, first, second)
			clock.advance(t, 25*time.Hour)
			third := receive(t, exports)
			select {
			case <-clock.armed:
			case <-time.After(5 * time.Second):
				t.Fatal("schedule did not finish retention")
			}
			for _, path := range []string{filepath.Join(own, old), first, second} {
				_, err := os.Stat(path)
				require.True(t, os.IsNotExist(err), path)
			}
			for _, path := range []string{filepath.Join(other, old), filepath.Join(own, "notes.jsonl"), third} {
				_, err := os.Stat(path)
				require.NoError(t, err)
			}
			if linkCreated {
				info, err := os.Lstat(link)
				require.NoError(t, err)
				require.NotZero(t, info.Mode()&os.ModeSymlink)
			}
			cancel()
			receive(t, done)
			select {
			case <-exports:
				t.Fatal("export after cancellation")
			default:
			}
		})
	}
}

func TestScheduleRejectsInvalidSettings(t *testing.T) {
	for _, settings := range []Settings{
		{Dir: t.TempDir(), StorageID: "../outside", Interval: time.Hour, Retain: time.Hour, Export: func(context.Context, string) error { return nil }},
		{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: 0, Retain: time.Hour, Export: func(context.Context, string) error { return nil }},
		{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: time.Hour, Retain: 0, Export: func(context.Context, string) error { return nil }},
		{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: time.Hour, Retain: time.Hour, InitialDelay: -time.Second, Export: func(context.Context, string) error { return nil }},
		{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: time.Hour, Retain: time.Hour},
	} {
		_, err := New(settings)
		require.Error(t, err)
	}
}

func TestScheduleInitialDelayDefersFirstExport(t *testing.T) {
	root := t.TempDir()
	exports := make(chan string, 2)
	schedule, err := New(Settings{
		Dir:          root,
		StorageID:    "012345abcdef",
		Interval:     30 * time.Second,
		InitialDelay: 5 * time.Second,
		Retain:       24 * time.Hour,
		Export: func(_ context.Context, path string) error {
			require.NoError(t, os.WriteFile(path, []byte("snapshot"), 0o600))
			exports <- path
			return nil
		},
	})
	require.NoError(t, err)
	clock := newFakeClock()
	clock.waits = make(chan time.Duration, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { schedule.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()

	// InitialDelay must arm before any export runs.
	receive(t, clock.armed)
	require.Equal(t, 5*time.Second, receive(t, clock.waits))
	select {
	case path := <-exports:
		t.Fatalf("unexpected export before InitialDelay elapsed: %s", path)
	default:
	}

	// Advance past InitialDelay to trigger the first export, then verify
	// subsequent waits use Interval.
	clock.mu.Lock()
	clock.now = clock.now.Add(5 * time.Second)
	now := clock.now
	clock.mu.Unlock()
	clock.tick <- now

	receive(t, exports)
	receive(t, clock.armed)
	require.Equal(t, 30*time.Second, receive(t, clock.waits))
	cancel()
	receive(t, done)
}

func TestScheduleInitialDelayCancellationSkipsExport(t *testing.T) {
	root := t.TempDir()
	exported := false
	schedule, err := New(Settings{
		Dir:          root,
		StorageID:    "012345abcdef",
		Interval:     time.Hour,
		InitialDelay: 5 * time.Second,
		Retain:       24 * time.Hour,
		Export: func(_ context.Context, _ string) error {
			exported = true
			return nil
		},
	})
	require.NoError(t, err)
	clock := newFakeClock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { schedule.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()

	receive(t, clock.armed)
	cancel()
	receive(t, done)
	require.False(t, exported)
}

func TestScheduleExportFailureKeepsOldBackupAndRetries(t *testing.T) {
	root := t.TempDir()
	own := filepath.Join(root, "012345abcdef")
	require.NoError(t, os.MkdirAll(own, 0o700))
	old := filepath.Join(own, "kata-backup-20260901T000000.000000000Z-abcdef.jsonl")
	require.NoError(t, os.WriteFile(old, []byte("old"), 0o600))
	attempts := 0
	reported := make(chan error, 1)
	exports := make(chan string, 1)
	schedule, err := New(Settings{Dir: root, StorageID: "012345abcdef", Interval: time.Hour, Retain: 24 * time.Hour, Export: func(_ context.Context, path string) error {
		attempts++
		if attempts == 1 {
			return errors.New("export unavailable")
		}
		require.NoError(t, os.WriteFile(path, []byte("snapshot"), 0o600))
		exports <- path
		return nil
	}})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	clock := newFakeClock()
	go func() { schedule.Run(ctx, clock, func(err error) { reported <- err }); close(done) }()
	require.ErrorContains(t, receive(t, reported), "export unavailable")
	_, err = os.Stat(old)
	require.NoError(t, err)
	clock.advance(t, time.Hour)
	receive(t, exports)
	cancel()
	receive(t, done)
}

// Contract: a backup folder that cannot be created at startup does not prevent
// creating the schedule; each snapshot attempt reports the directory error and
// creates the storage subdirectory once the parent becomes writable. Once
// established, a disappeared storage subdirectory fails instead of being
// recreated on an empty writable mount point, and recovers when it returns.
func TestScheduleStartsWhenBackupDirUnavailableAndRecovers(t *testing.T) {
	root := t.TempDir()
	mount := filepath.Join(root, "mount")
	// Block creation of mount/<storageID> with a regular file at mount so this
	// exercises directory creation failure portably (including as root and on Windows).
	require.NoError(t, os.WriteFile(mount, []byte("not-a-dir"), 0o600))

	reported := make(chan error, 2)
	exports := make(chan string, 2)
	schedule, err := New(Settings{
		Dir:       mount,
		StorageID: "012345abcdef",
		Interval:  time.Hour,
		Retain:    24 * time.Hour,
		Export: func(_ context.Context, path string) error {
			if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
				return err
			}
			exports <- path
			return nil
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	clock := newFakeClock()
	go func() { schedule.Run(ctx, clock, func(err error) { reported <- err }); close(done) }()

	require.ErrorContains(t, receive(t, reported), "backup directory:")
	select {
	case path := <-exports:
		t.Fatalf("unexpected export while backup dir unavailable: %s", path)
	default:
	}

	// Simulate mounting the backup drive and advancing to the next interval.
	require.NoError(t, os.Remove(mount))
	require.NoError(t, os.MkdirAll(mount, 0o700))
	clock.advance(t, time.Hour)

	path := receive(t, exports)
	_, err = os.Stat(path)
	require.NoError(t, err)
	// Wait until the worker finishes retention and arms the next interval
	// before unmounting the drive, so the rename cannot race os.ReadDir.
	receive(t, clock.armed)

	// Simulate unmounting the drive, leaving an empty writable mount point.
	// The established storage subdirectory must not be silently recreated on
	// the local disk.
	drive := filepath.Join(root, "drive-offline")
	require.NoError(t, os.Rename(mount, drive))
	require.NoError(t, os.MkdirAll(mount, 0o700))
	clock.mu.Lock()
	clock.now = clock.now.Add(time.Hour)
	now := clock.now
	clock.mu.Unlock()
	clock.tick <- now
	require.ErrorContains(t, receive(t, reported), "backup directory:")
	_, err = os.Stat(filepath.Join(mount, "012345abcdef"))
	require.True(t, os.IsNotExist(err), "must not recreate storage subdirectory on an unmounted mount point")

	// Remount the drive and confirm backups resume.
	receive(t, clock.armed)
	require.NoError(t, os.Remove(mount))
	require.NoError(t, os.Rename(drive, mount))
	clock.mu.Lock()
	clock.now = clock.now.Add(time.Hour)
	now = clock.now
	clock.mu.Unlock()
	clock.tick <- now
	resumed := receive(t, exports)
	_, err = os.Stat(resumed)
	require.NoError(t, err)

	cancel()
	receive(t, done)
}
