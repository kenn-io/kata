package client

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/storageinspect"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestAutoStartWaitsForSQLiteMigrationBeyondReadinessBudget(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(start) < 45*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("daemon.example:27123"), nil
		}
		target, err := autoStart(t.Context(), home)
		require.NoError(t, err)
		require.Equal(t, "http://daemon.example:27123", target.BaseURL)
	})
}

func TestAutoStartReportsChildExitAfterReadinessGrace(t *testing.T) {
	home := setupKataEnv(t)
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		if opts.Exited != nil {
			opts.Exited(errors.New("fixture startup failure"))
		}
		return nil
	}
	synctest.Test(t, func(t *testing.T) {
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) { return ensureDiscovery{}, nil }
		start := time.Now()
		_, err := autoStart(t.Context(), home)
		require.ErrorContains(t, err, "fixture startup failure")
		require.Equal(t, 5*time.Second, time.Since(start))
	})
}

func TestAutoStartWaitsForConcurrentCutoverOwnerAfterChildExits(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		if opts.Exited != nil {
			opts.Exited(errors.New("another process owns cutover"))
		}
		return nil
	}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(started) < 6*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("daemon.example:27123"), nil
		}
		target, err := autoStart(t.Context(), home)
		require.NoError(t, err)
		require.Equal(t, "http://daemon.example:27123", target.BaseURL)
	})
}

func TestWaitForDaemonStartupBoundsExitAfterLateCutoverLockObservation(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	exited := make(chan error, 1)
	exited <- errors.New("retry child exited during cutover")
	probeCalls := 0
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err := waitForDaemonStartupWithProbe(ctx, 5*time.Second, exited, func(context.Context) (bool, error) {
			return false, nil
		}, true, func(context.Context) bool {
			probeCalls++
			return probeCalls == 2
		}, func(context.Context) bool { return false })
		require.ErrorContains(t, err, "concurrent migration has stopped")
	})
}

func TestWaitForDaemonStartupRestartsGraceAfterCutoverLockReacquisition(t *testing.T) {
	exited := make(chan error, 1)
	exited <- errors.New("another process owns cutover")
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		locked := true
		err := waitForDaemonStartupWithProbe(t.Context(), 5*time.Second, exited, func(context.Context) (bool, error) {
			elapsed := time.Since(started)
			if elapsed >= 4*time.Second {
				locked = false
			}
			if elapsed >= 6*time.Second {
				locked = true
			}
			if elapsed >= 8*time.Second {
				locked = false
			}
			return elapsed >= 12*time.Second, nil
		}, true, func(context.Context) bool { return locked }, func(context.Context) bool { return false })
		require.NoError(t, err)
		require.Equal(t, 12*time.Second, time.Since(started))
	})
}

func TestWaitForDaemonStartupGrantsReadinessBudgetWhenCutoverEndsAtDeadline(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		// The deadline falls between 50ms ticks, so the last loop probe still
		// sees the lock and only the deadline handler sees its release.
		const wait = 5*time.Second + 25*time.Millisecond
		err := waitForDaemonStartupWithProbe(t.Context(), wait, make(chan error), func(context.Context) (bool, error) {
			return time.Since(started) >= 7*time.Second, nil
		}, true, func(context.Context) bool {
			return time.Since(started) < 5*time.Second+10*time.Millisecond
		}, func(context.Context) bool { return false })
		require.NoError(t, err)
		require.Equal(t, 7*time.Second, time.Since(started))
	})
}

// A daemon is usually ready within tens of milliseconds, so the first command
// after a cold start waits for one probe interval on top of the startup. A
// daemon that takes longer than a second is probed less often.
func TestWaitForDaemonStartupProbesOftenAtFirst(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	for _, tc := range []struct {
		name             string
		readyAt, noticed time.Duration
	}{
		{"fast start", 52 * time.Millisecond, 55 * time.Millisecond},
		{"slow start", 2030 * time.Millisecond, 2050 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				err := WaitForDaemonStartup(t.Context(), nil, 5*time.Second, nil, func(context.Context) (bool, error) {
					return time.Since(started) >= tc.readyAt, nil
				})
				require.NoError(t, err)
				require.Equal(t, tc.noticed, time.Since(started))
			})
		})
	}
}

func TestWaitForDaemonStartupAllowsCurrentSchemaConcurrentStarterGrace(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	require.NoError(t, source.Close())

	exited := make(chan error, 1)
	exited <- errors.New("fixture listener bind conflict")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := time.Now()
		const readyAt = 100 * time.Millisecond
		err := WaitForDaemonStartup(ctx, nil, 5*time.Second, exited, func(context.Context) (bool, error) {
			return time.Since(started) >= readyAt, nil
		})
		require.NoError(t, err)
		require.Equal(t, readyAt, time.Since(started))
	})
}

// Two starters during a replaced daemon's drain: one binds the listener and
// waits for the store, the other exits on the bind conflict. The exited
// starter must keep waiting while the store stays owned past the exit grace.
func TestWaitForDaemonStartupKeepsBudgetWhileStoreOwned(t *testing.T) {
	exited := make(chan error, 1)
	exited <- errors.New("fixture listener bind conflict")
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		const readyAt = 2 * daemonChildExitGrace
		err := waitForDaemonStartupWithProbe(t.Context(), 30*time.Second, exited, func(context.Context) (bool, error) {
			return time.Since(started) >= readyAt, nil
		}, true, func(context.Context) bool { return false }, func(context.Context) bool {
			return time.Since(started) < readyAt
		})
		require.NoError(t, err)
		require.Equal(t, readyAt, time.Since(started))
	})
}

func TestWaitForDaemonStartupReturnsChildExitForOldSchemaWithoutCutover(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	exited := make(chan error, 1)
	exited <- errors.New("fixture preflight failure")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := time.Now()
		err := WaitForDaemonStartup(ctx, nil, time.Second, exited, func(context.Context) (bool, error) {
			return false, nil
		})
		require.ErrorContains(t, err, "fixture preflight failure")
		require.Equal(t, daemonChildExitGrace, time.Since(started))
	})
}

func TestWaitForDaemonStartupBoundsOldSchemaWithoutChildOrCutover(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	source, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute+time.Second)
		defer cancel()
		started := time.Now()
		err := WaitForDaemonStartup(ctx, nil, 60*time.Second, nil, func(context.Context) (bool, error) {
			return false, nil
		})
		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		require.Equal(t, 60*time.Second, time.Since(started))
	})
}

func TestWaitForDaemonStartupExtendsBudgetWhileCutoverLockHeld(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute+time.Second)
		defer cancel()
		started := time.Now()
		err := WaitForDaemonStartup(ctx, nil, 60*time.Second, nil, func(context.Context) (bool, error) {
			return time.Since(started) >= 65*time.Second, nil
		})
		require.NoError(t, err)
		require.Equal(t, 65*time.Second, time.Since(started))
	})
}

func TestMigrationPendingUsesCutoverLockDuringSourceSwap(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	// The source pathname can briefly be absent while the lock owner installs
	// its replacement. Readiness polling must neither open it nor report failure.
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	require.True(t, storageMigrationPending(t.Context()))
	require.Equal(t, "SQLite", migrationBackendLabel(t.Context()))
	require.NoFileExists(t, filepath.Join(home, "kata.db"))
}

func TestMigrationPendingKeepsCutoverLockThroughSchemaPeek(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	path := filepath.Join(home, "kata.db")
	source, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `UPDATE meta SET value='28' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	inspector := &lockCheckingInspector{t: t, path: path}
	pending := sqliteMigrationPendingForPath(t.Context(), path, inspector)

	require.True(t, pending)
	require.True(t, inspector.peekCalled)
	require.False(t, inspector.cutoverLockAcquiredDuringPeek, "schema peek must run while the cutover lock is held")
}

// lockCheckingInspector reads real storage and records whether a competing
// process could take the cutover lock during that read.
type lockCheckingInspector struct {
	storageinspect.Inspector
	t                             *testing.T
	path                          string
	peekCalled                    bool
	cutoverLockAcquiredDuringPeek bool
}

func (i *lockCheckingInspector) PeekCurrentSchema(ctx context.Context) (int, bool, error) {
	i.peekCalled = true
	competingLock := flock.New(i.path + ".import.lock")
	acquired, err := competingLock.TryLock()
	require.NoError(i.t, err)
	i.cutoverLockAcquiredDuringPeek = acquired
	defer func() {
		if acquired {
			require.NoError(i.t, competingLock.Unlock())
		}
		require.NoError(i.t, competingLock.Close())
	}()
	return i.Inspector.PeekCurrentSchema(ctx)
}

func TestAutoStartWaitsForReadinessAfterCutoverUnlock(t *testing.T) {
	for _, unlockAfter := range []time.Duration{0, 2 * time.Second} {
		t.Run(unlockAfter.String(), func(t *testing.T) {
			home := setupKataEnv(t)
			t.Setenv("KATA_DSN", "")
			lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
			require.NoError(t, lock.Lock())
			t.Cleanup(func() { require.NoError(t, lock.Close()) })
			exited := make(chan error, 1)
			exited <- errors.New("another process owns cutover")
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				unlocked := false
				err := WaitForDaemonStartup(t.Context(), nil, 5*time.Second, exited, func(context.Context) (bool, error) {
					if !unlocked && time.Since(started) >= unlockAfter {
						require.NoError(t, lock.Unlock())
						unlocked = true
					}
					// The winner still opens storage and publishes its listener
					// after releasing the cutover lock.
					return time.Since(started) >= unlockAfter+4*time.Second, nil
				})
				require.NoError(t, err)
			})
		})
	}
}

func TestAutoStartProfileIgnoresDefaultHomeCutover(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	profileHome := t.TempDir()
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }
	discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) { return ensureDiscovery{}, nil }
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := time.Now()
		_, err := autoStartWithEnvironment(ctx, profileHome, nil, []string{
			"KATA_HOME=" + profileHome,
			"KATA_DSN=" + filepath.Join(profileHome, "kata.db"),
		})
		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		require.Equal(t, daemonStartupWait, time.Since(started))
	})
}

func TestAutoStartWaitsAfterOwnMigrationUnlock(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		unlocked := false
		err := WaitForDaemonStartup(t.Context(), nil, 5*time.Second, nil, func(context.Context) (bool, error) {
			if !unlocked && time.Since(started) >= 4*time.Second {
				require.NoError(t, lock.Unlock())
				unlocked = true
			}
			return time.Since(started) >= 6*time.Second, nil
		})
		require.NoError(t, err)
	})
}

type fakePostgresMigrationInspector struct {
	version      int
	current      int
	validateOnly bool
	peek         func(context.Context) (int, bool, error)
	locked       func(context.Context) (bool, error)
	probeCalls   atomic.Int32
	peekCalls    atomic.Int32
}

func (f *fakePostgresMigrationInspector) ReadProfileIdentity(context.Context, config.LocalProfileConfig) (string, int, error) {
	return "", 0, errors.New("unused")
}

func (f *fakePostgresMigrationInspector) PeekCurrentSchema(ctx context.Context) (int, bool, error) {
	f.peekCalls.Add(1)
	if f.peek != nil {
		return f.peek(ctx)
	}
	return f.version, f.validateOnly, nil
}

func (f *fakePostgresMigrationInspector) CurrentSchemaVersion() int {
	return f.current
}

func (f *fakePostgresMigrationInspector) PostgresMigrationLocked(ctx context.Context) (bool, error) {
	f.probeCalls.Add(1)
	if f.locked != nil {
		return f.locked(ctx)
	}
	return false, nil
}

func (f *fakePostgresMigrationInspector) ProfilePostgresMigrationLocked(ctx context.Context, _ config.LocalProfileConfig) (bool, error) {
	return f.PostgresMigrationLocked(ctx)
}

func TestAutoStartWaitsForPostgresBootstrapMigrationBeyondReadinessBudget(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	inspector := &fakePostgresMigrationInspector{version: 50, current: 56, validateOnly: false}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(start) < 45*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("daemon.example:27123"), nil
		}
		target, err := autoStart(t.Context(), home)
		require.NoError(t, err)
		require.Equal(t, "http://daemon.example:27123", target.BaseURL)
	})
}

func TestAutoStartDoesNotExtendWaitForPostgresValidateMode(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	inspector := &fakePostgresMigrationInspector{version: 50, current: 56, validateOnly: true}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }
	discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) { return ensureDiscovery{}, nil }
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := autoStart(t.Context(), home)
		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		require.Equal(t, daemonStartupWait, time.Since(start))
	})
}

func TestWaitForDaemonStartupWaitsForPostgresMigrationLockAfterChildExits(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		inspector := &fakePostgresMigrationInspector{
			version: 50,
			current: 56,
			locked: func(context.Context) (bool, error) {
				return time.Since(started) < 8*time.Second, nil
			},
		}
		previous := storageInspector
		UseStorageInspector(inspector)
		t.Cleanup(func() { UseStorageInspector(previous) })

		exited := make(chan error, 1)
		exited <- errors.New("concurrent starter lost bind race")
		err := WaitForDaemonStartup(t.Context(), nil, 5*time.Second, exited, func(context.Context) (bool, error) {
			return time.Since(started) >= 10*time.Second, nil
		})
		require.NoError(t, err)
		require.Equal(t, 10*time.Second, time.Since(started))
		// Probe must be throttled rather than running on every 50ms tick.
		require.Less(t, inspector.probeCalls.Load(), int32(25))
	})
}

func TestAutoStartDoesNotExtendWaitForPostgresValidateModeWithHeldLock(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	t.Setenv("KATA_POSTGRES_SCHEMA_MODE", "validate")
	inspector := &fakePostgresMigrationInspector{
		locked: func(ctx context.Context) (bool, error) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		},
	}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		if opts.Exited != nil {
			opts.Exited(errors.New("validate mode schema mismatch"))
		}
		return nil
	}
	discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) { return ensureDiscovery{}, nil }

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := autoStart(t.Context(), home)
		require.ErrorContains(t, err, "validate mode schema mismatch")
		require.Equal(t, daemonChildExitGrace, time.Since(started))
		require.Zero(t, inspector.probeCalls.Load(), "validate mode must not probe Postgres migration locks")
		require.Zero(t, inspector.peekCalls.Load(), "validate mode must not query meta during startup wait")
	})
}

func TestStorageMigrationPendingChecksPostgresLockBeforeBlockedMetadata(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	inspector := &fakePostgresMigrationInspector{
		current: 56,
		peek: func(ctx context.Context) (int, bool, error) {
			<-ctx.Done()
			return 0, false, ctx.Err()
		},
		locked: func(ctx context.Context) (bool, error) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		},
	}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		require.True(t, storageMigrationPending(t.Context()))
		require.Zero(t, time.Since(started), "held lock must short-circuit before blocked metadata read")
		require.Zero(t, inspector.peekCalls.Load())
	})
}

func TestAutoStartPostgresLockProbeSkipsMetadataReadWhenLocked(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	inspector := &fakePostgresMigrationInspector{
		current: 56,
		peek: func(ctx context.Context) (int, bool, error) {
			<-ctx.Done()
			return 0, false, ctx.Err()
		},
		locked: func(ctx context.Context) (bool, error) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		},
	}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(started) < 5*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("daemon.example:27123"), nil
		}
		_, err := autoStart(t.Context(), home)
		require.NoError(t, err)
		require.GreaterOrEqual(t, inspector.probeCalls.Load(), int32(3))
		require.Zero(t, inspector.peekCalls.Load(), "loop lock probe must read validate mode from config rather than blocking on meta")
	})
}

func TestWaitForSupervisedDaemonIgnoresPostgresLockInValidateMode(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	t.Setenv("KATA_POSTGRES_SCHEMA_MODE", "validate")
	inspector := &fakePostgresMigrationInspector{
		locked: func(context.Context) (bool, error) { return true, nil },
	}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	synctest.Test(t, func(t *testing.T) {
		_, err := waitForSupervisedDaemon(t.Context(), "/example/config.toml", migrationBackendLabel(t.Context()), storageMigrationLocked, func(context.Context) (ensureDiscovery, error) {
			return ensureDiscovery{}, nil
		})
		require.ErrorIs(t, err, ErrDaemonManagedExternally)
		require.NotContains(t, err.Error(), "migration is in progress")
		require.ErrorContains(t, err, "service manager")
		require.Zero(t, inspector.probeCalls.Load())
	})
}

func TestAutoStartWaitsForPostgresBootstrapMigrationLockWithLiveChild(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }

	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		inspector := &fakePostgresMigrationInspector{
			version:      56,
			current:      56,
			validateOnly: false,
			locked: func(ctx context.Context) (bool, error) {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				return time.Since(started) < 40*time.Second, nil
			},
		}
		previous := storageInspector
		UseStorageInspector(inspector)
		t.Cleanup(func() { UseStorageInspector(previous) })

		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(started) < 42*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("daemon.example:27123"), nil
		}
		target, err := autoStart(t.Context(), home)
		require.NoError(t, err)
		require.Equal(t, "http://daemon.example:27123", target.BaseURL)
	})
}

func TestWaitForSupervisedDaemonDetectsPostgresMigrationAfterTimeout(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	inspector := &fakePostgresMigrationInspector{
		version: 50,
		current: 56,
		locked: func(ctx context.Context) (bool, error) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		},
	}
	previous := storageInspector
	UseStorageInspector(inspector)
	t.Cleanup(func() { UseStorageInspector(previous) })

	synctest.Test(t, func(t *testing.T) {
		_, err := waitForSupervisedDaemon(t.Context(), "/example/config.toml", migrationBackendLabel(t.Context()), storageMigrationLocked, func(context.Context) (ensureDiscovery, error) {
			return ensureDiscovery{}, nil
		})
		require.ErrorIs(t, err, ErrDaemonManagedExternally)
		require.ErrorContains(t, err, "PostgreSQL migration is in progress")
		require.NotContains(t, err.Error(), "restart it")
	})
}

func TestWaitForSupervisedDaemonCancelDuringMigrationWarnsNotToInterrupt(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := waitForSupervisedDaemon(ctx, filepath.Join(home, "config.toml"), migrationBackendLabel(t.Context()), storageMigrationLocked, func(ctx context.Context) (ensureDiscovery, error) {
		cancel()
		return ensureDiscovery{}, ctx.Err()
	})
	require.ErrorIs(t, err, ErrDaemonManagedExternally)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "SQLite migration is in progress")
	require.ErrorContains(t, err, "do not interrupt the daemon")
	require.NotContains(t, err.Error(), "restart it")
}

func TestWaitForSupervisedProfileSQLiteFromPostgresHomeReportsSQLiteLabel(t *testing.T) {
	setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	profileHome := t.TempDir()
	profileDSN := filepath.Join(profileHome, "kata.db")
	lock := flock.New(profileDSN + ".import.lock")
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	profile := config.LocalProfileConfig{Home: profileHome, DSN: profileDSN}
	resolved := ResolvedDaemon{
		LocalProfile: &LocalProfileIdentity{
			DataDir: filepath.Join(profileHome, "missing-runtime"),
		},
	}

	synctest.Test(t, func(t *testing.T) {
		_, err := waitForSupervisedProfile(t.Context(), resolved, profile)
		require.ErrorIs(t, err, ErrDaemonManagedExternally)
		require.ErrorContains(t, err, "SQLite migration is in progress")
		require.NotContains(t, err.Error(), "PostgreSQL")
	})
}

func TestAutoStartPostgresProbeSkipsFastStartAndBacksOffUnreachable(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_DSN", "postgres://user@127.0.0.1:5432/kata?sslmode=disable")
	originalStart, originalDiscover := startDetachedDaemonForEnsure, discoverDaemonForAutoStart
	t.Cleanup(func() { startDetachedDaemonForEnsure, discoverDaemonForAutoStart = originalStart, originalDiscover })
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error { return nil }

	t.Run("fast_start_makes_zero_postgres_probes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			inspector := &fakePostgresMigrationInspector{
				version: 56,
				current: 56,
				locked: func(ctx context.Context) (bool, error) {
					<-ctx.Done()
					return false, ctx.Err()
				},
			}
			previous := storageInspector
			UseStorageInspector(inspector)
			t.Cleanup(func() { UseStorageInspector(previous) })

			discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
				if time.Since(started) < 200*time.Millisecond {
					return ensureDiscovery{}, nil
				}
				return compatibleEnsureDiscovery("daemon.example:27123"), nil
			}
			target, err := autoStart(t.Context(), home)
			require.NoError(t, err)
			require.Equal(t, "http://daemon.example:27123", target.BaseURL)
			require.Equal(t, 200*time.Millisecond, time.Since(started))
			require.Zero(t, inspector.probeCalls.Load())
		})
	})

	t.Run("unreachable_probe_does_not_stall_readiness_polling", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			inspector := &fakePostgresMigrationInspector{
				version: 56,
				current: 56,
				locked: func(ctx context.Context) (bool, error) {
					<-ctx.Done()
					return false, ctx.Err()
				},
			}
			previous := storageInspector
			UseStorageInspector(inspector)
			t.Cleanup(func() { UseStorageInspector(previous) })

			discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
				if time.Since(started) < 3500*time.Millisecond {
					return ensureDiscovery{}, nil
				}
				return compatibleEnsureDiscovery("daemon.example:27123"), nil
			}
			target, err := autoStart(t.Context(), home)
			require.NoError(t, err)
			require.Equal(t, "http://daemon.example:27123", target.BaseURL)
			// Probe starts at 1s, times out at 3s, then backs off so readiness
			// at 3.5s is noticed on the next 50ms tick without another 2s block.
			require.Equal(t, 3500*time.Millisecond, time.Since(started))
			require.Equal(t, int32(1), inspector.probeCalls.Load())
		})
	})
}
