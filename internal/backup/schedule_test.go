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
	"go.kenn.io/kit/safefileio"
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

func TestScheduleBacksUpImmediatelyWithExistingBackup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "012345abcdef")
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kata-backup-20261002T000000.000000000Z-abcdef.jsonl"), []byte("old"), 0o600))
	clock := newFakeClock()
	clock.waits = make(chan time.Duration, 1)
	started := clock.Now()
	exports := make(chan time.Time, 1)
	s, err := New(Settings{Dir: root, StorageID: "012345abcdef", Interval: time.Hour, Keep: 2, Export: func(context.Context, string) error { exports <- clock.Now(); return nil }})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()
	require.Equal(t, started, receive(t, exports))
	cancel()
	receive(t, done)
}

func TestScheduleCatchesUpAfterClockAdvances(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, safefileio.EnsurePrivateDir(filepath.Join(root, "012345abcdef")))
	clock := newFakeClock()
	clock.waits = make(chan time.Duration, 2)
	exports := make(chan struct{}, 2)
	s, err := New(Settings{Dir: root, StorageID: "012345abcdef", Interval: 24 * time.Hour, Keep: 2, Export: func(context.Context, string) error { exports <- struct{}{}; return nil }})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx, clock, func(err error) { t.Error(err) }); close(done) }()
	receive(t, exports)
	require.Equal(t, time.Minute, receive(t, clock.waits))
	clock.advance(t, 24*time.Hour)
	receive(t, exports)
	cancel()
	receive(t, done)
}

func TestScheduleRetriesUnavailableDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "012345abcdef")
	exports := make(chan struct{}, 1)
	s, err := New(Settings{Dir: root, StorageID: "012345abcdef", Interval: time.Hour, Keep: 2, Export: func(context.Context, string) error { exports <- struct{}{}; return nil }})
	require.NoError(t, err)
	clock := newFakeClock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	errs := make(chan error, 1)
	go func() { s.Run(ctx, clock, func(err error) { errs <- err }); close(done) }()
	require.Error(t, receive(t, errs))
	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	clock.advance(t, time.Hour)
	receive(t, exports)
	cancel()
	receive(t, done)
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
			require.NoError(t, safefileio.EnsurePrivateDir(own))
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
			newer := filepath.Join(own, "kata-backup-20260902T000000.000000000Z-abcdef.jsonl")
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
		{Dir: t.TempDir(), StorageID: "012345abcdef", Interval: time.Hour, Retain: time.Hour},
	} {
		_, err := New(settings)
		require.Error(t, err)
	}
}

func TestScheduleExportFailureKeepsOldBackupAndRetries(t *testing.T) {
	root := t.TempDir()
	own := filepath.Join(root, "012345abcdef")
	require.NoError(t, safefileio.EnsurePrivateDir(own))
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
