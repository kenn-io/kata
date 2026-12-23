package client

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

func TestManagedExternallyDoesNotAutostart(t *testing.T) {
	for _, defaultLimit := range []bool{false, true} {
		t.Run(fmt.Sprintf("default_limit=%t", defaultLimit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The default context has no deadline: the documented limit is 30s.
				deadline, waited := 100*time.Millisecond, 100*time.Millisecond
				if defaultLimit {
					deadline, waited = 0, 30*time.Second
				}
				home := setupKataEnv(t)
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n[auth]\ntoken_env = 'SUPERVISOR_ONLY_TOKEN'\n"), 0600))
				state := patchEnsureHooks(t, "v0.2.0", "http://spawned")
				ctx := t.Context()
				if deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, deadline)
					defer cancel()
				}
				start := time.Now()
				_, err := ensureLocalRunningTarget(ctx)
				require.ErrorContains(t, err, "managed externally")
				require.Equal(t, waited, time.Since(start))
				require.Zero(t, state.startCalls)
				require.Zero(t, state.stopCalls)
				if deadline > 0 {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			})
		})
	}
}

func TestSupervisedProfileIdentityTimeoutPendingTick(t *testing.T) {
	// select chooses randomly between the pending retry tick and context expiry.
	for range 64 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 125*time.Millisecond)
			defer cancel()
			probe := &profileIdentityTimeout{profile: "work"}
			_, err := waitForSupervisedDaemon(ctx, "/example/config.toml", "SQLite",
				func(context.Context) bool { return false },
				func(ctx context.Context) (ensureDiscovery, error) {
					if ctx.Err() != nil {
						return ensureDiscovery{}, &LocalDaemonUnreachableError{cause: ctx.Err()}
					}
					// The identity request outlasts the retry interval.
					<-ctx.Done()
					return ensureDiscovery{}, probe
				})
			require.ErrorIs(t, err, probe)
			var advised interface{ RecoveryAdvice() string }
			require.ErrorAs(t, err, &advised)
			require.Contains(t, advised.RecoveryAdvice(), probe.RecoveryAdvice())
		})
	}
}

func TestSupervisedProfileIdentityTimeout(t *testing.T) {
	for _, migrating := range []bool{false, true} {
		t.Run(fmt.Sprintf("migrating=%t", migrating), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				probe := &profileIdentityTimeout{profile: "work"}
				_, err := waitForSupervisedDaemon(ctx, "/example/config.toml", "SQLite",
					func(context.Context) bool { return migrating },
					func(context.Context) (ensureDiscovery, error) { return ensureDiscovery{}, probe })
				require.ErrorIs(t, err, ErrDaemonManagedExternally)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				var advised interface{ RecoveryAdvice() string }
				require.ErrorAs(t, err, &advised)
				hint := advised.RecoveryAdvice()
				if migrating {
					require.ErrorContains(t, err, "do not interrupt the daemon")
					require.NotContains(t, hint, "restart")
				} else {
					require.Contains(t, hint, "service manager")
				}
				require.Contains(t, hint, probe.RecoveryAdvice())
			})
		})
	}
}

func TestManagedExternallyUnreachableDetail(t *testing.T) {
	t.Run("wrapped deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			probe := &LocalDaemonUnreachableError{PID: 123, Address: "127.0.0.1:1234", DataDir: "/example/runtime", cause: fmt.Errorf("probe: %w", context.DeadlineExceeded)}
			_, err := waitForSupervisedDaemon(t.Context(), "/example/config.toml", "SQLite", func(context.Context) bool { return false }, func(context.Context) (ensureDiscovery, error) {
				return ensureDiscovery{}, probe
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, 1, strings.Count(err.Error(), "context deadline exceeded"))
		})
	})
	t.Run("caller cancels while probing", func(t *testing.T) {
		setupKataEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := waitForSupervisedDaemon(ctx, "/example/config.toml", "SQLite", func(context.Context) bool { return false }, func(ctx context.Context) (ensureDiscovery, error) {
			cancel()
			return ensureDiscovery{}, ctx.Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		var advised interface{ RecoveryAdvice() string }
		require.ErrorAs(t, err, &advised)
		require.Empty(t, advised.RecoveryAdvice())
	})
	t.Run("last typed probe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			probe := &LocalDaemonUnreachableError{PID: 123, Address: "127.0.0.1:1234", DataDir: "/example/runtime", VerifiedProcess: true, WebOrigin: "http://127.0.0.1:1234", cause: errors.New("probe failed")}
			_, err := waitForSupervisedDaemon(t.Context(), "/example/config.toml", "SQLite", func(context.Context) bool { return false }, func(context.Context) (ensureDiscovery, error) {
				return ensureDiscovery{}, probe
			})
			require.Equal(t, 1, strings.Count(err.Error(), "service manager"))
			var advised interface{ RecoveryAdvice() string }
			require.ErrorAs(t, err, &advised)
			require.Equal(t, 1, strings.Count(advised.RecoveryAdvice(), "service manager"))
		})
	})
	t.Run("migration retains profiling URL", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			probe := &LocalDaemonUnreachableError{PID: 123, WebOrigin: "http://127.0.0.1:1234", VerifiedProcess: true, cause: errors.New("probe failed")}
			_, err := waitForSupervisedDaemon(t.Context(), "/example/config.toml", "SQLite", func(context.Context) bool { return true }, func(context.Context) (ensureDiscovery, error) {
				return ensureDiscovery{}, probe
			})
			require.ErrorContains(t, err, "http://127.0.0.1:1234/debug/pprof/goroutine?debug=2")
			require.NotContains(t, err.Error(), "kill -QUIT")
			require.NotContains(t, err.Error(), "Restart it")
		})
	})
	for _, clear := range []bool{false, true} {
		t.Run(fmt.Sprintf("clear=%t", clear), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cause := fmt.Errorf("daemon endpoint unreachable: %w", ErrLocalDaemonUnreachable)
				calls := 0
				scan := func(context.Context) (ensureDiscovery, error) {
					calls++
					if clear && calls > 1 {
						return ensureDiscovery{}, nil
					}
					return ensureDiscovery{}, cause
				}
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				_, err := waitForSupervisedDaemon(ctx, "/example/config.toml", "SQLite", func(context.Context) bool { return false }, scan)
				require.ErrorIs(t, err, ErrDaemonManagedExternally)
				if clear {
					require.NotErrorIs(t, err, cause)
				} else {
					require.ErrorIs(t, err, cause)
					require.ErrorContains(t, err, "service manager")
					require.ErrorContains(t, err, "autostart = false")
				}
			})
		})
	}
}

func TestDaemonRecoveryAdvice(t *testing.T) {
	t.Run("unverified process retains profiling URL", func(t *testing.T) {
		err := &LocalDaemonUnreachableError{PID: 123, WebOrigin: "http://127.0.0.1:1234"}
		require.Contains(t, err.RecoveryAdvice(), "http://127.0.0.1:1234/debug/pprof/goroutine?debug=2")
		require.NotContains(t, err.RecoveryAdvice(), "kill -QUIT")
	})
	t.Run("verified process", func(t *testing.T) {
		err := &LocalDaemonUnreachableError{PID: 123, VerifiedProcess: true, autoStarted: true, WebOrigin: "http://127.0.0.1:1234"}
		require.Contains(t, err.RecoveryAdvice(), "http://127.0.0.1:1234/debug/pprof/goroutine?debug=2")
		require.Contains(t, err.RecoveryAdvice(), "Wait during startup or migration")
		require.Contains(t, err.RecoveryAdvice(), "rerun the original command")
		require.Contains(t, err.RecoveryAdvice(), "any command that autostarts")
		require.Contains(t, err.RecoveryAdvice(), "daemon status, daemon diagnose, and health only inspect")
		if runtime.GOOS != "windows" {
			require.Contains(t, err.RecoveryAdvice(), "kill -QUIT 123")
		}
	})
	t.Run("profile with quote", func(t *testing.T) {
		err := &LocalDaemonUnreachableError{PID: 123, VerifiedProcess: true, Profile: "team's profile", ProfileAutostart: true}
		command := `kata --daemon 'team'"'"'s profile' daemon recover`
		if runtime.GOOS == "windows" {
			command = `kata --daemon 'team''s profile' daemon recover`
		}
		require.Contains(t, err.RecoveryAdvice(), command)
	})
}

func TestDiscoveryDeadlineAfterEarlierUnreachableRuntime(t *testing.T) {
	setupKataEnv(t)
	child, _ := startLongLivedTestProcess(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		scan := func(ctx context.Context, dir string) iter.Seq2[liveDaemon, error] {
			return liveDaemonsUsing(ctx, dir, func(string) ([]kitdaemon.RuntimeRecord, error) {
				return []kitdaemon.RuntimeRecord{
					{PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:1234"},
					{PID: child.Process.Pid, Network: "tcp", Address: "127.0.0.1:5678"},
				}, nil
			}, func(ctx context.Context, address string) (string, PingInfo, error) {
				if address == "127.0.0.1:1234" {
					return "", PingInfo{}, errors.New("first probe failed")
				}
				<-ctx.Done()
				return "", PingInfo{}, ctx.Err()
			})
		}
		_, _, err := discoverResolved(ctx, "/example/runtime", scan)
		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		require.ErrorContains(t, err, "127.0.0.1:1234")
	})
}

func TestManagedExternallyProfileDoesNotAutostart(t *testing.T) {
	for _, oldSchema := range []bool{false, true} {
		t.Run(fmt.Sprintf("old_schema=%t", oldSchema), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				profile, root := localProfileFixture(t)
				require.NoError(t, os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte("autostart = false\n"), 0600))
				if oldSchema {
					stageStorageSchema(t, filepath.Join(profile.Home, "kata.db"), db.CurrentSchemaVersion()-1)
				}
				selection, err := InspectSelection(t.Context(), root, "")
				require.NoError(t, err)
				orig := startDetachedDaemonForEnsure
				t.Cleanup(func() { startDetachedDaemonForEnsure = orig })
				starts := 0
				startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error {
					starts++
					return errors.New("unexpected spawn")
				}
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				_, err = ensureLocalProfile(ctx, selection)
				require.ErrorIs(t, err, ErrDaemonManagedExternally)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Zero(t, starts)
			})
		})
	}
}

func TestManagedExternallyDoesNotWaitForStartLock(t *testing.T) {
	home := setupKataEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n"), 0600))
	server, pings := restartGapDaemon(t, "", "")
	require.NoError(t, writeRuntimeRecord(t, home, strings.TrimPrefix(server.URL, "http://")))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	// The start lock stays held until this function returns, so waiting on it
	// would still time out even with headroom for loaded loopback probes.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	running, err := ensureLocalRunningTarget(ctx)
	require.NoError(t, err)
	require.Equal(t, server.URL, running.BaseURL)
	require.GreaterOrEqual(t, pings.Load(), int32(2))
}

// A current home's runtime directory that has lost owner-only permissions is
// repaired by ordinary discovery, as it is when autostart is enabled.
func TestManagedExternallyRepairsCurrentHomeRuntimeDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := setupKataEnv(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n"), 0600))
		ns, err := daemonruntime.NewNamespace()
		require.NoError(t, err)
		makeRuntimeDirectoryInsecureForTest(t, ns.DataDir)
		state := patchEnsureHooks(t, "v0.2.0", "http://spawned")
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err = ensureLocalRunningTarget(ctx)
		require.ErrorIs(t, err, ErrDaemonManagedExternally)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, safefileio.ValidatePrivateDir(ns.DataDir))
		require.Zero(t, state.startCalls)
	})
}

// restartGapDaemon is a live daemon whose first ping fails, as during a
// supervisor restart. Its instance endpoint requires the bearer token, if any.
func restartGapDaemon(t *testing.T, uid, token string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	pings := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/instance" && r.Header.Get("Authorization") != "Bearer "+token:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v1/instance":
			_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
		case pings.Add(1) == 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, currentVersionForEnsure(), os.Getpid())
		}
	}))
	t.Cleanup(server.Close)
	return server, pings
}

func TestExternallyManagedVersionErrorGuidesByDirection(t *testing.T) {
	patchEnsureHooks(t, "v0.2.0", "http://spawned")
	err := externallyManagedVersionError(PingInfo{Version: "v0.1.0"})
	require.ErrorIs(t, err, ErrDaemonNotReplaceable)
	require.ErrorContains(t, err, "v0.1.0")
	require.ErrorContains(t, err, "v0.2.0")
	require.ErrorContains(t, err, "service manager")
	err = externallyManagedVersionError(PingInfo{Version: "v0.3.0"})
	require.ErrorIs(t, err, ErrDaemonNotReplaceable)
	require.ErrorContains(t, err, "use a newer kata binary")
}

func TestSupervisedDaemonReportsStaleReason(t *testing.T) {
	patchEnsureHooks(t, "v0.2.0", "http://spawned")
	for _, tc := range []struct {
		name, version, skip, want, absent string
	}{
		{"same version", "v0.2.0", "", "the daemon has no web UI; restart it with your service manager", "differs"},
		{"older version", "v0.1.0", "", "differs from this kata binary", "no web UI"},
		{"skipped version check", "v0.1.0", "1", "the daemon has no web UI; restart it with your service manager", "differs"},
		{"newer version", "v0.3.0", "", "use a newer kata binary", "no web UI"},
		{"skipped newer version", "v0.3.0", "1", "use a newer kata binary", "no web UI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", tc.skip)
			ctx := context.WithValue(t.Context(), requireWebAssetsKey{}, true)
			_, err := waitForSupervisedDaemon(ctx, "config.toml", "SQLite", func(context.Context) bool { return false }, func(context.Context) (ensureDiscovery, error) {
				return ensureDiscovery{Outcome: daemonScanStale, Daemon: liveDaemon{Info: PingInfo{Service: daemonServiceName, Version: tc.version}, Record: kitdaemon.RuntimeRecord{Metadata: map[string]string{"web_capabilities": "loopback,sse,placeholder-assets"}}}}, nil
			})
			require.ErrorIs(t, err, ErrDaemonNotReplaceable)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), tc.absent)
		})
	}
}

// The daemon's own auth.token_env is supervisor-owned: selection must accept it
// unresolved beside a separate catalog credential, and the live wait must send
// that catalog credential, retry a transport failure and still check identity.
func TestSupervisedProfileCatalogCredentialAuthenticatesLiveDaemon(t *testing.T) {
	profile, root := localProfileFixture(t)
	t.Setenv("KATA_AUTH_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte("autostart = false\n[auth]\ntoken_env = 'KATA_AUTH_TOKEN'\n"), 0600))
	configPath := filepath.Join(os.Getenv("KATA_HOME"), "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("[[daemon]]\nname = 'work'\nlocal = true\nhome = %q\ninstance_uid = %q\ntoken = 'client-token'\n", profile.Home, profile.InstanceUID)), 0600)) //nolint:gosec // G703: configPath is the test's own KATA_HOME catalog.
	selection, err := InspectSelection(t.Context(), root, "")
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(profile.Home, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, safefileio.EnsurePrivateDir(ns.DataDir)) // profile directories are validated, never repaired
	server, pings := restartGapDaemon(t, profile.InstanceUID, "client-token")
	other, _ := restartGapDaemon(t, "01HZZZZZZZZZZZZZZZZZZZZZ01", "client-token")
	publish := func(daemon *httptest.Server) {
		_, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{Service: "kata", PID: os.Getpid(), Address: strings.TrimPrefix(daemon.URL, "http://"), Network: "tcp"})
		require.NoError(t, err)
	}
	publish(server)
	resolved, err := ensureLocalProfile(t.Context(), selection)
	require.NoError(t, err)
	require.Equal(t, server.URL, resolved.BaseURL)
	require.GreaterOrEqual(t, pings.Load(), int32(2))
	publish(other)
	_, err = ensureLocalProfile(t.Context(), selection)
	require.ErrorIs(t, err, ErrProfileIdentityMismatch)
}

// A read-only StartWith request is still an implicit start: with autostart
// disabled it waits for the supervisor and never runs the executable.
func TestReadOnlyStartWithRespectsDisabledAutostart(t *testing.T) {
	for _, profile := range []bool{false, true} {
		t.Run(fmt.Sprintf("profile=%t", profile), func(t *testing.T) {
			root := ""
			if profile {
				var fixture config.LocalProfileConfig
				fixture, root = localProfileFixture(t)
				require.NoError(t, os.WriteFile(filepath.Join(fixture.Home, "config.toml"), []byte("autostart = false\n"), 0600))
			} else {
				home := setupKataEnv(t)
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n"), 0600))
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				_, _, err := DiscoverSelected(ctx, DiscoverRequest{
					WorkspaceStart: root, ReadOnly: true,
					StartWith: filepath.Join(t.TempDir(), "kata-must-not-run"),
				})
				require.ErrorIs(t, err, ErrDaemonManagedExternally)
				require.NotErrorIs(t, err, ErrDaemonStartFailed)
			})
		})
	}
}

// A supervisor-restarted daemon that is still migrating SQLite storage must not
// be reported as needing a restart, which could interrupt the migration.
func TestManagedExternallyReportsMigrationInProgress(t *testing.T) {
	for _, profile := range []bool{false, true} {
		t.Run(fmt.Sprintf("profile=%t", profile), func(t *testing.T) {
			var wait func(context.Context) error
			var storeHome string
			if profile {
				fixture, root := localProfileFixture(t)
				require.NoError(t, os.WriteFile(filepath.Join(fixture.Home, "config.toml"), []byte("autostart = false\n"), 0600))
				selection, err := InspectSelection(t.Context(), root, "")
				require.NoError(t, err)
				storeHome = fixture.Home
				wait = func(ctx context.Context) error { _, err := ensureLocalProfile(ctx, selection); return err }
			} else {
				storeHome = setupKataEnv(t)
				t.Setenv("KATA_DSN", "")
				require.NoError(t, os.WriteFile(filepath.Join(storeHome, "config.toml"), []byte("autostart = false\n"), 0600))
				wait = func(ctx context.Context) error { _, err := ensureLocalRunningTarget(ctx); return err }
			}
			lock := flock.New(filepath.Join(storeHome, "kata.db.import.lock"))
			require.NoError(t, lock.Lock())
			t.Cleanup(func() { require.NoError(t, lock.Close()) })
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				err := wait(ctx)
				require.ErrorIs(t, err, ErrDaemonManagedExternally)
				require.ErrorContains(t, err, "migration is in progress")
				require.NotContains(t, err.Error(), "restart it")
			})
		})
	}
}
