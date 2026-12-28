package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestDiscoveryReplacesPlaceholderOnlyWithReleaseAssets(t *testing.T) {
	oldVersion := currentVersionForEnsure
	t.Cleanup(func() { currentVersionForEnsure = oldVersion })
	currentVersionForEnsure = func() string { return "v0.23.0" }
	for _, tc := range []struct {
		name, version, capabilities string
		assets, skip                bool
		want                        daemonScanOutcome
	}{
		{"same release placeholder", "v0.23.0", "loopback,sse,placeholder-assets", true, false, daemonScanStale},
		{"source CLI placeholder", "v0.23.0", "loopback,sse,placeholder-assets", false, false, daemonScanCompatible},
		{"release daemon", "v0.23.0", "loopback,sse", true, false, daemonScanCompatible},
		{"version-check-disabled", "v0.23.0", "loopback,sse,placeholder-assets", true, true, daemonScanStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skip := ""
			if tc.skip {
				skip = "1"
			}
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", skip)
			ctx := context.WithValue(t.Context(), requireWebAssetsKey{}, tc.assets)
			scan := func(context.Context, string) iter.Seq2[liveDaemon, error] {
				return func(yield func(liveDaemon, error) bool) {
					yield(liveDaemon{Info: PingInfo{Service: "kata", Version: tc.version}, Record: kitdaemon.RuntimeRecord{Metadata: map[string]string{"web_capabilities": tc.capabilities}}}, nil)
				}
			}
			found, err := discoverForEnsureUsing(ctx, "", scan)
			require.NoError(t, err)
			assert.Equal(t, tc.want, found.Outcome)
		})
	}
}

// A binary that cannot open the storage cannot replace the daemon serving it,
// so the live daemon must keep running.
func TestEnsureRunningKeepsDaemonWhenStorageSchemaIsNewerThanBinary(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	stageStorageSchema(t, filepath.Join(tmp, "kata.db"), db.CurrentSchemaVersion()+1)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "newer-build", "pid": os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	state := patchEnsureHooks(t, "older-build", "http://replacement-daemon")

	_, err := EnsureRunning(t.Context())

	require.ErrorIs(t, err, ErrDaemonNotReplaceable)
	assert.Zero(t, state.stopCalls, "the live daemon must not be stopped")
	assert.Zero(t, state.startCalls)
	for _, want := range []string{
		"newer-build", "older-build",
		fmt.Sprintf("schema_version %d", db.CurrentSchemaVersion()+1),
		fmt.Sprintf("binary schema %d", db.CurrentSchemaVersion()),
		"use a newer kata binary",
	} {
		assert.Contains(t, err.Error(), want)
	}
}

// Client-only programs do not install a storage inspector. They cannot tell
// whether a replacement could open the storage, so the live daemon stays.
func TestEnsureRunningKeepsDaemonWithoutStorageInspector(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	stageStorageSchema(t, filepath.Join(tmp, "kata.db"), db.CurrentSchemaVersion())
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "old-build", "pid": os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	state := patchEnsureHooks(t, "new-build", "http://replacement-daemon")
	previous := storageInspector
	UseStorageInspector(nil)
	t.Cleanup(func() { UseStorageInspector(previous) })

	_, err := EnsureRunning(t.Context())

	require.ErrorIs(t, err, ErrStorageInspectorUnavailable)
	assert.Zero(t, state.stopCalls, "the live daemon must not be stopped")
	assert.Zero(t, state.startCalls)
}

func TestEnsureRunningReplacesDaemonWhenStorageSchemaIsSupported(t *testing.T) {
	for _, schema := range []int{db.CurrentSchemaVersion() - 1, db.CurrentSchemaVersion()} {
		t.Run(fmt.Sprint(schema), func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			tmp := setupKataEnv(t)
			stageStorageSchema(t, filepath.Join(tmp, "kata.db"), schema)
			_, addr := startMockDaemonPing(t, map[string]any{
				"ok": true, "service": "kata", "version": "v0.18.0", "pid": os.Getpid(),
			})
			require.NoError(t, writeRuntimeRecord(t, tmp, addr))
			state := patchEnsureHooks(t, "v0.19.0", "http://replacement-daemon")

			url, err := EnsureRunning(t.Context())

			require.NoError(t, err)
			assert.Equal(t, "http://replacement-daemon", url)
			assert.Equal(t, 1, state.stopCalls)
			assert.Equal(t, 1, state.startCalls)
		})
	}
}

func TestEnsureRunningDevMigrationConsentBeforeStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		build   string
		env     string
		schema  int
		replace bool
	}{
		{"dev_older_refused", "dev", "", db.CurrentSchemaVersion() - 1, false},
		{"dev_older_consented", "dev", "1", db.CurrentSchemaVersion() - 1, true},
		{"dev_current_allowed", "dev", "", db.CurrentSchemaVersion(), true},
		{"release_older_allowed", "v0.19.0", "", db.CurrentSchemaVersion() - 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			t.Setenv("KATA_ALLOW_DEV_MIGRATION", tc.env)
			tmp := setupKataEnv(t)
			stageStorageSchema(t, filepath.Join(tmp, "kata.db"), tc.schema)
			_, addr := startMockDaemonPing(t, map[string]any{
				"ok": true, "service": "kata", "version": "v0.18.0", "pid": os.Getpid(),
			})
			require.NoError(t, writeRuntimeRecord(t, tmp, addr))
			state := patchEnsureHooks(t, tc.build, "http://replacement-daemon")

			url, err := EnsureRunning(t.Context())
			if !tc.replace {
				require.ErrorIs(t, err, ErrDaemonNotReplaceable)
				assert.Contains(t, err.Error(), "--allow-dev-migration")
				assert.Contains(t, err.Error(), "KATA_ALLOW_DEV_MIGRATION=1")
				assert.Zero(t, state.stopCalls, "refused upgrade must leave serving daemon running")
				assert.Zero(t, state.startCalls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "http://replacement-daemon", url)
			assert.Equal(t, 1, state.stopCalls)
			assert.Equal(t, 1, state.startCalls)
		})
	}
}

func TestEnsureRunningKeepsNewerReleaseDaemon(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "v0.19.0", "pid": os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	state := patchEnsureHooks(t, "v0.18.0", "http://replacement-daemon")

	_, err := EnsureRunning(t.Context())

	require.ErrorIs(t, err, ErrDaemonNotReplaceable)
	assert.Zero(t, state.stopCalls, "the newer daemon must not be stopped")
	assert.Zero(t, state.startCalls)
	assert.Contains(t, err.Error(), "kata daemon v0.19.0 is newer than this kata binary v0.18.0")
	assert.Contains(t, err.Error(), "use a newer kata binary")
}

// Only two release versions have a defined order. Development builds report a
// commit (gabc1234) or a git-describe suffix whose semver order is wrong, so
// they keep replacing any daemon that differs.
func TestEnsureRunningReplacesDaemonUnlessItIsANewerRelease(t *testing.T) {
	for _, tt := range []struct{ daemon, binary string }{
		{daemon: "v0.18.0", binary: "v0.19.0"},
		{daemon: "v0.19.0", binary: "v0.19.0-3-gabc1234"},
		{daemon: "v0.19.0", binary: "gabc1234-dirty"},
		{daemon: "v0.20.0-rc.1", binary: "v0.19.0"},
	} {
		t.Run(tt.daemon+" from "+tt.binary, func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			tmp := setupKataEnv(t)
			_, addr := startMockDaemonPing(t, map[string]any{
				"ok": true, "service": "kata", "version": tt.daemon, "pid": os.Getpid(),
			})
			require.NoError(t, writeRuntimeRecord(t, tmp, addr))
			state := patchEnsureHooks(t, tt.binary, "http://replacement-daemon")

			url, err := EnsureRunning(t.Context())

			require.NoError(t, err)
			assert.Equal(t, "http://replacement-daemon", url)
			assert.Equal(t, 1, state.stopCalls)
		})
	}
}

// stageStorageSchema creates a SQLite database at path whose
// meta.schema_version is schema.
func stageStorageSchema(t *testing.T, path string, schema int) {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "UPDATE meta SET value=? WHERE key='schema_version'", fmt.Sprint(schema))
	require.NoError(t, err)
	require.NoError(t, store.Close())
}

func TestEnsureRunningRestartsWhenDaemonVersionDiffers(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)

	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     os.Getpid(),
	})

	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	restore := patchEnsureHooks(t, "new-version", "http://new-daemon")
	url, err := EnsureRunning(t.Context())
	require.NoError(t, err)

	assert.Equal(t, "http://new-daemon", url)
	assert.Equal(t, 1, restore.stopCalls)
	assert.Equal(t, 1, restore.startCalls)
}

func TestEnsureRunningDiscoveryWaitsForStartLockBeforeStoppingDaemon(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)

	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     os.Getpid(),
	})

	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	restore := patchEnsureHooks(t, "new-version", "http://new-daemon")
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, err = EnsureRunning(ctx)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, restore.stopCalls, "another restart owns validation; its daemon must keep running")
}

func TestEnsureRunningDiscoveryWaitsForStartLockWhenDaemonUnreachable(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	require.NoError(t, writeRuntimeRecord(t, tmp, "unix://"+filepath.Join(tmp, "missing.sock")))
	state := patchEnsureHooks(t, "new-version", "http://new-daemon")
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	_, err = discoverForEnsure(t.Context(), ns.DataDir)
	require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer func() {
		if release != nil {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type result struct {
		url string
		err error
	}
	results := make(chan result, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		url, err := EnsureRunning(ctx)
		results <- result{url: url, err: err}
	}()
	defer func() { cancel(); <-done }()

	select {
	case got := <-results:
		t.Fatalf("discovery returned while restart held the start lock: %v", got.err)
	case <-time.After(200 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; discovery must wait while the restart holds the start lock.
	}

	wantURL, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "new-version", "pid": os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	release()
	release = nil

	got := <-results
	require.NoError(t, got.err)
	assert.Equal(t, wantURL, got.url)
	assert.Zero(t, state.stopCalls)
	assert.Zero(t, state.startCalls)
}

func TestEnsureRunningReportsUnreachableDaemonWhenStartLockWaitExpires(t *testing.T) {
	tmp := setupKataEnv(t)
	address := "unix://" + filepath.Join(tmp, "missing.sock")
	require.NoError(t, writeRuntimeRecord(t, tmp, address))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := EnsureRunning(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		assert.Contains(t, err.Error(), address)
		assert.Contains(t, err.Error(), strconv.Quote(filepath.Join(ns.DataDir, "daemon.log")))
		assert.Contains(t, err.Error(), fmt.Sprintf("pid %d", os.Getpid()))
	})
}

func TestEnsureRunningRestartsWhenDaemonVersionUnknown(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)

	_, addr := startMockDaemonPing(t, map[string]any{"ok": true})

	require.NoError(t, writeRuntimeRecord(t, tmp, addr))
	restore := patchEnsureHooks(t, "new-version", "http://new-daemon")
	url, err := EnsureRunning(t.Context())
	require.NoError(t, err)

	assert.Equal(t, "http://new-daemon", url)
	assert.Equal(t, 1, restore.stopCalls)
	assert.Equal(t, 1, restore.startCalls)
}

func TestEnsureLocalRunningIgnoresRemoteOverride(t *testing.T) {
	t.Setenv("KATA_SERVER", "http://100.64.0.5:7777")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
	setupKataEnv(t)
	restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://local-daemon")

	url, err := EnsureLocalRunning(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "http://local-daemon", url)
	assert.Equal(t, 1, restore.startCalls)
}

func TestEnsureRunningTargetMarksEnvironmentRemote(t *testing.T) {
	srv := pingingServer(t)
	t.Setenv("KATA_SERVER", srv.URL)

	target, err := EnsureRunningTarget(t.Context())

	require.NoError(t, err)
	assert.Equal(t, srv.URL, target.BaseURL)
	assert.True(t, target.ConfiguredRemote)
}

func TestEnsureRunningTargetMarksWorkspaceConfigRemote(t *testing.T) {
	srv := pingingServer(t)
	t.Setenv("KATA_SERVER", "")
	workspace := t.TempDir()
	t.Chdir(workspace)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"),
		[]byte("version = 1\n\n[project]\nidentity = \"example.test/spoke-project\"\nname = \"spoke-project\"\n"),
		0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"),
		[]byte("version = 1\n\n[server]\nurl = \""+srv.URL+"\"\n"),
		0o600))

	target, err := EnsureRunningTarget(t.Context())

	require.NoError(t, err)
	assert.Equal(t, srv.URL, target.BaseURL)
	assert.True(t, target.ConfiguredRemote)
}

func TestEnsureRunningTargetMarksLocalDiscovery(t *testing.T) {
	t.Setenv("KATA_SERVER", "")
	setupKataEnv(t)
	restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://local-daemon")

	target, err := EnsureRunningTarget(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "http://local-daemon", target.BaseURL)
	assert.False(t, target.ConfiguredRemote)
	assert.Equal(t, 1, restore.startCalls)
}

func TestEnsureRunningTargetRetainsSelectedLocalEndpoint(t *testing.T) {
	t.Setenv("KATA_SERVER", "")
	home := setupKataEnv(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": currentVersionForEnsure(),
	})
	require.NoError(t, writeRuntimeRecord(t, home, addr))

	target, err := EnsureRunningTarget(t.Context())

	require.NoError(t, err)
	assert.Equal(t, addr, target.Address)
	assert.Equal(t, "tcp", target.Network)
	assert.Equal(t, "http", target.Scheme)
	assert.Equal(t, "http://"+addr, target.BaseURL)
}

func TestDiscoverForEnsureThreeOutcomes(t *testing.T) {
	tests := []struct {
		name        string
		pingPayload map[string]any
		want        daemonScanOutcome
	}{
		{name: "no live record", want: daemonScanNone},
		{
			name: "live and compatible",
			pingPayload: map[string]any{
				"ok": true, "service": "kata", "version": "test-version", "pid": os.Getpid(),
			},
			want: daemonScanCompatible,
		},
		{
			name: "live but stale build",
			pingPayload: map[string]any{
				"ok": true, "service": "kata", "version": "old-version", "pid": os.Getpid(),
			},
			want: daemonScanStale,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			tmp := setupKataEnv(t)
			origVersion := currentVersionForEnsure
			currentVersionForEnsure = func() string { return "test-version" }
			t.Cleanup(func() { currentVersionForEnsure = origVersion })

			wantURL := ""
			wantAddress := ""
			if tt.pingPayload != nil {
				wantURL, wantAddress = startMockDaemonPing(t, tt.pingPayload)
				require.NoError(t, writeRuntimeRecord(t, tmp, wantAddress))
			}
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)

			got, err := discoverForEnsure(t.Context(), ns.DataDir)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Outcome)
			if tt.want == daemonScanNone {
				assert.Empty(t, got.Daemon.BaseURL)
				return
			}
			assert.Equal(t, wantURL, got.Daemon.BaseURL)
			assert.Equal(t, wantAddress, got.Daemon.Record.Endpoint().ConfigAddress())
			assert.Equal(t, os.Getpid(), got.Daemon.Record.PID)
		})
	}
}

func TestDiscoverForEnsurePreservesScanErrors(t *testing.T) {
	t.Run("runtime store", func(t *testing.T) {
		_, err := discoverForEnsure(t.Context(), "relative-data-dir")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be absolute")
	})

	t.Run("context cancellation", func(t *testing.T) {
		tmp := setupKataEnv(t)
		require.NoError(t, writeRuntimeRecord(t, tmp, "unix://"+filepath.Join(tmp, "missing.sock")))
		ns, err := daemonruntime.NewNamespace()
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err = discoverForEnsure(ctx, ns.DataDir)

		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestDiscoverWebRuntime(t *testing.T) {
	record := kitdaemon.RuntimeRecord{
		PID: 4242,
		Metadata: map[string]string{
			"web_origin":        "http://127.0.0.1:27123",
			"web_origin_stable": "true",
			"web_capabilities":  "loopback,sse",
		},
	}

	discovered, err := DiscoverWebRuntime(record)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:27123", discovered.Origin)
	assert.True(t, discovered.OriginStable)
	assert.Equal(t, []string{"loopback", "sse"}, discovered.Capabilities)
}

func TestAutoStartUsesKitDetachedStarter(t *testing.T) {
	setupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": currentVersionForEnsure(),
		"pid":     os.Getpid(),
	})

	orig := startDetachedDaemonForEnsure
	var got kitdaemon.StartDetachedOptions
	startDetachedDaemonForEnsure = func(ctx context.Context, opts kitdaemon.StartDetachedOptions) error {
		require.NoError(t, ctx.Err())
		got = opts
		_, err := fmt.Fprintln(opts.Stdout, "daemon stdout")
		require.NoError(t, err)
		_, err = fmt.Fprintln(opts.Stderr, "daemon stderr")
		require.NoError(t, err)
		_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
			PID:       os.Getpid(),
			Address:   addr,
			StartedAt: time.Now().UTC(),
		})
		return err
	}
	t.Cleanup(func() { startDetachedDaemonForEnsure = orig })

	target, err := autoStart(t.Context(), ns.DataDir)

	require.NoError(t, err)
	assert.Equal(t, "http://"+addr, target.BaseURL)
	assert.Equal(t, addr, target.Address)
	assert.Equal(t, []string{"daemon", "start", "--foreground"}, got.Args)
	assert.True(t, got.RefuseEphemeral)
	assert.Contains(t, got.Env, daemonruntime.AutoStartMarkerEnv+"=1")

	logData, err := os.ReadFile(filepath.Join(ns.DataDir, "daemon.log"))
	require.NoError(t, err)
	assert.Contains(t, string(logData), "daemon stdout")
	assert.Contains(t, string(logData), "daemon stderr")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(ns.DataDir, "daemon.log"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestWithDaemonLogNamesTheLog(t *testing.T) {
	failed := errors.New("start failed")
	dataDir := t.TempDir()
	assert.Equal(t, "start failed", WithDaemonLog(failed, dataDir, -1).Error(), "no log to name")

	path := filepath.Join(dataDir, "daemon.log")
	require.NoError(t, os.WriteFile(path, []byte("Error: earlier\nstarting\nError: reason\ndetails\nhint: retry\n"), 0o600))
	assert.Equal(t, "start failed; inspect "+path, WithDaemonLog(failed, dataDir, -1).Error())
	// A refused restart can end in a hint, and agent output shows only line one.
	hinted := fmt.Errorf("%w\nhint: run it again", failed)
	named := WithDaemonLog(hinted, dataDir, -1)
	assert.Equal(t, "start failed; inspect "+path+"\nhint: run it again", named.Error())
	assert.ErrorIs(t, named, failed)
	got := WithDaemonLog(failed, dataDir, int64(len("Error: earlier\n")))
	assert.Equal(t, "start failed: reason; inspect "+path+"\ndetails", got.Error())
	assert.ErrorIs(t, got, failed)

	require.NoError(t, os.WriteFile(path, []byte("Error: earlier\nstarting\n"), 0o600))
	assert.Equal(t, "start failed; inspect "+path, WithDaemonLog(failed, dataDir, int64(len("Error: earlier\n"))).Error())

	const letter = "e\u0301"
	require.NoError(t, os.WriteFile(path, []byte("Error: "+strings.Repeat(letter, 2000)), 0o600))
	assert.Equal(t, "start failed: "+strings.Repeat(letter, 4096/len(letter))+"; inspect "+path, WithDaemonLog(failed, dataDir, 0).Error())
}

func TestAutoStartReportsRestrictedStateDirectoryBeforeSpawn(t *testing.T) {
	dataDir := setupKataEnv(t)
	originalCheckState := checkDaemonStateForEnsure
	originalStart := startDetachedDaemonForEnsure
	checkDaemonStateForEnsure = func(string) error {
		return os.ErrPermission
	}
	started := false
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error {
		started = true
		return nil
	}
	t.Cleanup(func() {
		checkDaemonStateForEnsure = originalCheckState
		startDetachedDaemonForEnsure = originalStart
	})

	_, err := autoStart(t.Context(), dataDir)

	require.ErrorIs(t, err, os.ErrPermission)
	assert.Contains(t, err.Error(), "check filesystem permissions or sandbox access and retry")
	assert.Contains(t, err.Error(), dataDir)
	assert.False(t, started, "daemon should not be spawned when its state directory is inaccessible")
}

func TestAutoStartAllowsDaemonStartupBeyondFiveSeconds(t *testing.T) {
	dataDir := setupKataEnv(t)
	originalStart := startDetachedDaemonForEnsure
	originalDiscover := discoverDaemonForAutoStart
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error {
		return nil
	}
	t.Cleanup(func() {
		startDetachedDaemonForEnsure = originalStart
		discoverDaemonForAutoStart = originalDiscover
	})

	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(startedAt) < 6*time.Second {
				return ensureDiscovery{}, nil
			}
			return compatibleEnsureDiscovery("127.0.0.1:27123"), nil
		}

		target, err := autoStart(t.Context(), dataDir)

		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:27123", target.BaseURL)
	})
}

func TestAutoStartWaitsForUnreachableSpawnedDaemonToBecomeReady(t *testing.T) {
	dataDir := setupKataEnv(t)
	originalStart := startDetachedDaemonForEnsure
	originalDiscover := discoverDaemonForAutoStart
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error {
		return nil
	}
	t.Cleanup(func() {
		startDetachedDaemonForEnsure = originalStart
		discoverDaemonForAutoStart = originalDiscover
	})

	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			if time.Since(startedAt) < 6*time.Second {
				return ensureDiscovery{}, fmt.Errorf("%w: listener not ready", ErrLocalDaemonUnreachable)
			}
			return compatibleEnsureDiscovery("127.0.0.1:27123"), nil
		}

		target, err := autoStart(t.Context(), dataDir)

		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:27123", target.BaseURL)
	})
}

func TestAutoStartReportsPersistentUnreachableDaemonAfterReadinessDeadline(t *testing.T) {
	dataDir := setupKataEnv(t)
	originalStart := startDetachedDaemonForEnsure
	originalDiscover := discoverDaemonForAutoStart
	startDetachedDaemonForEnsure = func(context.Context, kitdaemon.StartDetachedOptions) error {
		return nil
	}
	t.Cleanup(func() {
		startDetachedDaemonForEnsure = originalStart
		discoverDaemonForAutoStart = originalDiscover
	})

	synctest.Test(t, func(t *testing.T) {
		probeErr := fmt.Errorf("%w: daemon pid 123 at unix:///tmp/kata.sock", ErrLocalDaemonUnreachable)
		discoverDaemonForAutoStart = func(context.Context, string) (ensureDiscovery, error) {
			return ensureDiscovery{}, probeErr
		}

		_, err := autoStart(t.Context(), dataDir)

		require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
		assert.ErrorIs(t, err, probeErr)
		assert.Contains(t, err.Error(), "daemon pid 123")
		assert.NotContains(t, err.Error(), "failed to start within")
	})
}

func TestStopRunningDaemonsDoesNotSignalUnverifiedRuntimePID(t *testing.T) {
	tmp := setupKataEnv(t)
	cmd, waitCh := startLongLivedTestProcess(t)

	require.NoError(t, writeRuntimeRecordForPID(t, tmp, cmd.Process.Pid, "127.0.0.1:1"))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.ErrorIs(t, stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash), ErrLocalDaemonUnreachable)

	select {
	case err := <-waitCh:
		t.Fatalf("unverified runtime PID was signaled; process exited with %v", err)
	case <-time.After(200 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the unverified PID must never be signaled, so nothing ends the process
	}
}

func TestEnsureLocalRunningDoesNotStartWhenRestartProbeFails(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if probes.Add(1) > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "service": "kata", "version": "old-version", "pid": os.Getpid(),
		})
	}))
	t.Cleanup(server.Close)
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), strings.TrimPrefix(server.URL, "http://")))
	origStart := startDaemonForEnsure
	startCalls := 0
	startDaemonForEnsure = func(context.Context, string) (RunningDaemon, error) {
		startCalls++
		return RunningDaemon{}, nil
	}
	t.Cleanup(func() { startDaemonForEnsure = origStart })

	_, err := EnsureLocalRunning(t.Context())
	assert.ErrorIs(t, err, ErrLocalDaemonUnreachable)
	assert.Zero(t, startCalls)
}

func TestNewHTTPClientWithoutAuthSkipsDeadRuntimeRecords(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are unsupported on Windows")
	}
	tmp := setupKataEnv(t)
	socket := filepath.Join(t.TempDir(), "kata.sock")
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/ping" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "kata"})
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// A dead PID pointing at a socket path that does not exist, plus the
	// live record. Construction must reach the live one.
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, deadPID(t), "unix:///nonexistent/kata.sock"))
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), "unix://"+socket))

	c, err := newHTTPClientWithoutAuth(t.Context(), UnixBase, Opts{Timeout: 2 * time.Second})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, UnixBase+"/api/v1/ping", nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestNewHTTPClientWithoutAuthSkipsLiveTCPRuntimeBeforeUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are unsupported on Windows")
	}
	tmp := setupKataEnv(t)
	_, tcpAddress := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": currentVersionForEnsure(),
	})
	tcpProcess, _ := startLongLivedTestProcess(t)
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, tcpProcess.Process.Pid, tcpAddress))

	// This test's name makes a t.TempDir socket path exceed the macOS limit.
	socketDir, err := os.MkdirTemp("", "sock-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(socketDir)) })
	socket := filepath.Join(socketDir, "kata.sock")
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/ping":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true, "service": "kata", "version": currentVersionForEnsure(),
				})
			case "/ready":
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), "unix://"+socket))

	c, err := newHTTPClientWithoutAuth(t.Context(), UnixBase, Opts{Timeout: 2 * time.Second})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, UnixBase+"/ready", nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
}

// deadPID returns a PID that is not alive: a child process that has already
// been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=TestEnsureSleepHelperProcess", "--") //nolint:gosec // test helper starts this test binary
	cmd.Env = append(os.Environ(), "KATA_ENSURE_SLEEP_HELPER=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	require.NoError(t, stdin.Close())
	_ = cmd.Wait()
	return pid
}

func startLongLivedTestProcess(t *testing.T) (*exec.Cmd, <-chan error) {
	t.Helper()
	// t.Cleanup owns this process; t.Context() would kill it before that runs.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0], "-test.run=TestEnsureSleepHelperProcess", "--") //nolint:gosec // test helper starts this test binary
	cmd.Env = append(os.Environ(), "KATA_ENSURE_SLEEP_HELPER=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	waitCh := make(chan error, 1)
	waitDone := make(chan struct{})
	go func() {
		waitCh <- cmd.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-waitDone
		}
	})
	return cmd, waitCh
}

func TestEnsureSleepHelperProcess(_ *testing.T) {
	if os.Getenv("KATA_ENSURE_SLEEP_HELPER") != "1" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestStopRunningDaemonsSignalsVerifiedIncompatibleRuntime(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), addr))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)

	origSignal := signalDaemonStopForEnsure
	var signaled kitdaemon.RuntimeRecord
	var signaledDBHash string
	signalDaemonStopForEnsure = func(rec kitdaemon.RuntimeRecord, dbhash string) error {
		signaled = rec
		signaledDBHash = dbhash
		return os.Remove(filepath.Join(ns.DataDir, fmt.Sprintf("daemon.%d.json", rec.PID)))
	}
	t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })

	require.NoError(t, stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash))
	assert.Equal(t, os.Getpid(), signaled.PID)
	assert.Equal(t, ns.DBHash, signaledDBHash)
}

func TestStopRunningDaemonsDoesNotSignalAfterProbeDeadline(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	child, _ := startLongLivedTestProcess(t)
	oldPID, blockedPID := os.Getpid(), child.Process.Pid
	if fmt.Sprint(oldPID) > fmt.Sprint(blockedPID) {
		oldPID, blockedPID = blockedPID, oldPID
	}
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "old-version", "pid": oldPID,
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, oldPID, addr))
	deadline := make(chan struct{})
	blocked := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(deadline)
		<-r.Context().Done()
	}))
	t.Cleanup(blocked.Close)
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, blockedPID, strings.TrimPrefix(blocked.URL, "http://")))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	origSignal := signalDaemonStopForEnsure
	signals := 0
	signalDaemonStopForEnsure = func(kitdaemon.RuntimeRecord, string) error {
		signals++
		return nil
	}
	t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })
	ctx := probeDeadlineContext{Context: t.Context(), done: deadline}
	err = stopRunningDaemons(ctx, ns.DataDir, ns.DBHash)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
	assert.Contains(t, err.Error(), strings.TrimPrefix(blocked.URL, "http://"))
	assert.Zero(t, signals)
}

// probeDeadlineContext expires when the later endpoint receives its probe.
type probeDeadlineContext struct {
	context.Context
	done <-chan struct{}
}

func (c probeDeadlineContext) Done() <-chan struct{} { return c.done }
func (c probeDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return c.Context.Err()
	}
}

func TestDaemonDiscoveryPreservesRecordPublishedDuringProbe(t *testing.T) {
	tmp := setupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	store := kitdaemon.RuntimeStore{Dir: ns.DataDir}
	const (
		oldAddress         = "127.0.0.1:41001"
		replacementAddress = "127.0.0.1:41002"
	)
	otherPID := 1
	if os.Getpid() == otherPID {
		otherPID = 2
	}
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), oldAddress))

	published := false
	scan := func(ctx context.Context, dir string) iter.Seq2[liveDaemon, error] {
		return liveDaemonsUsing(ctx, dir, listRuntimeRecords, func(_ context.Context, address string) (string, PingInfo, error) {
			switch address {
			case oldAddress:
				if published {
					return "", PingInfo{}, errors.New("old endpoint probed more than once")
				}
				// Startup publishes a fresh record at the reused PID path while
				// discovery is waiting for the old endpoint's response.
				_, writeErr := store.Write(kitdaemon.NewRuntimeRecord("kata", currentVersionForEnsure(),
					kitdaemon.Endpoint{Network: "tcp", Address: replacementAddress}))
				if writeErr != nil {
					return "", PingInfo{}, writeErr
				}
				published = true
				return "http://" + oldAddress, PingInfo{
					OK: true, Service: "kata", Version: "old-version", PID: otherPID,
				}, nil
			case replacementAddress:
				return "http://" + replacementAddress, PingInfo{
					OK: true, Service: "kata", Version: currentVersionForEnsure(), PID: os.Getpid(),
				}, nil
			default:
				return "", PingInfo{}, fmt.Errorf("unexpected probe address %q", address)
			}
		})
	}

	_, found, err := discoverUsing(t.Context(), ns.DataDir, scan)
	require.NoError(t, err)
	require.False(t, found)
	require.True(t, published)

	url, found, err := discoverUsing(t.Context(), ns.DataDir, scan)
	require.NoError(t, err)
	require.True(t, found, "the newly published daemon must remain discoverable")
	assert.Equal(t, "http://"+replacementAddress, url)
}

func TestEnsureRunningStartsAfterLegacyDaemonExits(t *testing.T) {
	tmp := setupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	unrelated, _ := startLongLivedTestProcess(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "service": "kata", "version": currentVersionForEnsure(), "pid": os.Getpid(),
		})
	}))
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")
	// This legacy record predates the unrelated process now holding its PID.
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: unrelated.Process.Pid, Address: address, StartedAt: time.Unix(1, 0),
	})
	require.NoError(t, err)
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), address))
	_, found, err := Discover(t.Context(), ns.DataDir)
	require.NoError(t, err)
	require.True(t, found)

	// The real daemon exits normally; the stale legacy record remains.
	server.Close()
	path, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	state := patchEnsureHooks(t, currentVersionForEnsure(), "http://new-daemon")
	url, err := EnsureLocalRunning(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "http://new-daemon", url)
	assert.Equal(t, 1, state.startCalls)
}

func TestDaemonDiscoverySkipsReusedPIDAtSameEndpoint(t *testing.T) {
	for _, staleFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("staleFirst=%t", staleFirst), func(t *testing.T) {
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			tmp := setupKataEnv(t)
			unrelated, _ := startLongLivedTestProcess(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true, "service": "kata", "version": "old-version", "pid": os.Getpid(),
				})
			}))
			t.Cleanup(server.Close)
			addr := strings.TrimPrefix(server.URL, "http://")
			require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), addr))
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			startedAt := time.Now().Add(time.Hour)
			if staleFirst {
				startedAt = time.Now().Add(-time.Hour)
			}
			// An old record has no process identity, and its PID now belongs
			// to another live process. Both records point at the current daemon.
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
				PID: unrelated.Process.Pid, Address: addr, StartedAt: startedAt,
			})
			require.NoError(t, err)

			found, err := discoverForEnsure(t.Context(), ns.DataDir)
			require.NoError(t, err)
			require.Equal(t, os.Getpid(), found.Daemon.Record.PID)

			origSignal := signalDaemonStopForEnsure
			var signaled []int
			signalDaemonStopForEnsure = func(rec kitdaemon.RuntimeRecord, _ string) error {
				signaled = append(signaled, rec.PID)
				server.Close()
				return os.Remove(filepath.Join(ns.DataDir, fmt.Sprintf("daemon.%d.json", rec.PID)))
			}
			t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })

			require.NoError(t, stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash))
			assert.Equal(t, []int{os.Getpid()}, signaled)
		})
	}
}

func TestStopRunningDaemonsReportsUnreachableDaemonRemainingAfterSignal(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	child, _ := startLongLivedTestProcess(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     child.Process.Pid,
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, child.Process.Pid, addr))
	unreachableAddress := "unix://" + filepath.Join(tmp, "missing.sock")
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), unreachableAddress))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)

	origSignal := signalDaemonStopForEnsure
	signalDaemonStopForEnsure = func(rec kitdaemon.RuntimeRecord, _ string) error {
		return os.Remove(filepath.Join(ns.DataDir, fmt.Sprintf("daemon.%d.json", rec.PID)))
	}
	t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })

	err = stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash)

	require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
	assert.Contains(t, err.Error(), unreachableAddress)
}

func TestStopRunningDaemonsReturnsSignalError(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     os.Getpid(),
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), addr))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)

	origSignal := signalDaemonStopForEnsure
	signalDaemonStopForEnsure = func(kitdaemon.RuntimeRecord, string) error {
		return assert.AnError
	}
	t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })

	err = stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash)
	require.ErrorIs(t, err, assert.AnError)
}

func TestStopRunningDaemonsErrorsOnUnverifiableIncompatibleRuntime(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), addr))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	err = stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PID could not be verified")

	_, err = os.Stat(filepath.Join(ns.DataDir, fmt.Sprintf("daemon.%d.json", os.Getpid())))
	assert.NoError(t, err, "unverifiable reachable daemon runtime file should be preserved")
}

// Discovery can select a daemon whose process identity cannot be checked, but
// automatic replacement must not signal it on that unverified identity.
func TestStopRunningDaemonsRefusesUnverifiableIdentity(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	setupKataEnv(t)
	helper, _ := startLongLivedTestProcess(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "old-version", "pid": helper.Process.Pid,
	})
	ns := writeUnverifiableRecord(t, helper.Process.Pid, addr, nil)
	signals := 0
	origSignal := signalDaemonStopForEnsure
	signalDaemonStopForEnsure = func(kitdaemon.RuntimeRecord, string) error {
		signals++
		return nil
	}
	t.Cleanup(func() { signalDaemonStopForEnsure = origSignal })

	err := stopRunningDaemons(t.Context(), ns.DataDir, ns.DBHash)

	require.ErrorContains(t, err, "stop it manually")
	assert.Zero(t, signals)
}

func TestEnsureRunningRefusesUnverifiableCapableDaemon(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	home := setupKataEnv(t)
	stageStorageSchema(t, filepath.Join(home, "kata.db"), db.CurrentSchemaVersion())
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "v0.1.0", "pid": os.Getpid(),
	})
	writeUnverifiableRecord(t, os.Getpid(), addr, map[string]string{
		daemonruntime.RuntimeRestartExecutableKey: "1",
	})
	originalVersion, originalRestart := currentVersionForEnsure, RestartLocalDaemon
	t.Cleanup(func() {
		currentVersionForEnsure, RestartLocalDaemon = originalVersion, originalRestart
	})
	currentVersionForEnsure = func() string { return "v0.2.0" }
	requests := 0
	RestartLocalDaemon = func(context.Context, *daemonruntime.Namespace, kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error) {
		requests++
		return kitdaemon.RuntimeRecord{}, assert.AnError
	}

	_, err := EnsureRunning(t.Context())

	assert.Zero(t, requests)
	require.ErrorContains(t, err, "process identity cannot be verified; stop it manually")
}

// A stale unverifiable record can share an endpoint another daemon now owns;
// its browser metadata is accepted only when the endpoint reports its PID.
func TestDiscoverWebRuntimeForUnverifiableRecordRequiresMatchingPID(t *testing.T) {
	setupKataEnv(t)
	helper, _ := startLongLivedTestProcess(t)
	for _, tc := range []struct {
		name    string
		pingPID int
		wantErr bool
	}{
		{name: "matching PID", pingPID: helper.Process.Pid},
		{name: "endpoint reused by another daemon", pingPID: os.Getpid(), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseURL, addr := startMockDaemonPing(t, map[string]any{
				"ok": true, "service": "kata", "version": "test-version", "pid": tc.pingPID,
			})
			ns := writeUnverifiableRecord(t, helper.Process.Pid, addr, map[string]string{
				"web_origin": "http://127.0.0.1:27123", "web_origin_stable": "true", "web_capabilities": "loopback,sse",
			})

			_, err := discoverWebRuntimeForBaseURL(t.Context(), ns.DataDir, baseURL, "")

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func writeUnverifiableRecord(t *testing.T, pid int, addr string, metadata map[string]string) *daemonruntime.Namespace {
	t.Helper()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	path, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: pid, ProcessIdentityV2: "unverifiable", Network: "tcp", Address: addr,
		Metadata: metadata, StartedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(path) })
	return ns
}

func TestEnsureRunningReportsLiveUnreachableDaemonWithoutAutoStart(t *testing.T) {
	for _, custom := range []bool{false, true} {
		name := "ordinary socket"
		if custom {
			name = "socket containing synthetic host"
		}
		t.Run(name, func(t *testing.T) {
			if custom && runtime.GOOS == "windows" {
				t.Skip("Unix sockets are unsupported on Windows")
			}
			tmp := setupKataEnv(t)
			socketDir, err := os.MkdirTemp("", "sock-")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(socketDir)) })
			socket := filepath.Join(socketDir, "missing.sock")
			if custom {
				socket = socketDir + "/http://kata.invalid/missing.sock"
			}
			address := "unix://" + socket
			require.NoError(t, writeRuntimeRecord(t, tmp, address))
			restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://new-daemon")

			_, err = EnsureRunning(t.Context())

			require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
			assert.Contains(t, err.Error(), fmt.Sprintf("daemon pid %d is running", os.Getpid()))
			assert.Contains(t, err.Error(), address)
			assert.Contains(t, err.Error(), `Get "/api/v1/ping"`)
			if custom {
				assert.Contains(t, err.Error(), "dial unix "+socket)
			} else {
				assert.NotContains(t, err.Error(), "kata.invalid")
			}
			unreachable, ok := errors.AsType[*LocalDaemonUnreachableError](err)
			require.True(t, ok)
			assert.Equal(t, os.Getpid(), unreachable.PID)
			assert.Equal(t, address, unreachable.Address)
			urlErr, ok := errors.AsType[*url.Error](err)
			require.True(t, ok)
			assert.Equal(t, "http://kata.invalid/api/v1/ping", urlErr.URL)
			assert.Zero(t, restore.startCalls)
		})
	}
}

func TestEnsureRunningPrioritizesUnreachableDaemonOverIncompatibleDaemon(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	tmp := setupKataEnv(t)
	child, _ := startLongLivedTestProcess(t)
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok":      true,
		"service": "kata",
		"version": "old-version",
		"pid":     child.Process.Pid,
	})
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, child.Process.Pid, addr))
	unreachableAddress := "unix://" + filepath.Join(tmp, "missing.sock")
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), unreachableAddress))
	restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://new-daemon")

	_, err := EnsureRunning(t.Context())

	require.ErrorIs(t, err, ErrLocalDaemonUnreachable)
	assert.Contains(t, err.Error(), unreachableAddress)
	assert.Zero(t, restore.stopCalls)
	assert.Zero(t, restore.startCalls)
}

func TestDiscoverIgnoresRuntimeRecordWhosePIDWasReused(t *testing.T) {
	tmp := setupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:               os.Getpid(),
		ProcessIdentity:   identity,
		ProcessIdentityV2: mismatchedProcessIdentity(t, identity),
		Address:           "unix://" + filepath.Join(tmp, "missing.sock"),
		StartedAt:         time.Now().UTC(),
	})
	require.NoError(t, err)

	_, ok, err = Discover(t.Context(), ns.DataDir)

	require.NoError(t, err)
	assert.False(t, ok)
}

// A record whose identity this process cannot check is still probed, and
// accepted only when its endpoint reports the record's PID.
func TestDiscoverProbesUnverifiableRecord(t *testing.T) {
	setupKataEnv(t)
	helper, _ := startLongLivedTestProcess(t)
	var hits atomic.Int32
	_, addr := startCountingPing(t, &hits, helper.Process.Pid)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	for _, tc := range []struct {
		name      string
		startedAt time.Time
		want      bool
	}{
		{name: "live PID", startedAt: time.Now().UTC(), want: true},
		// A record published before its PID's process was created names a reused PID.
		{name: "reused PID", startedAt: time.Unix(1, 0), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
				PID: helper.Process.Pid, ProcessIdentityV2: "unverifiable",
				Network: "tcp", Address: addr, StartedAt: tc.startedAt,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.Remove(path) })

			url, ok, err := Discover(t.Context(), ns.DataDir)

			require.NoError(t, err)
			require.Equal(t, tc.want, ok)
			if tc.want {
				assert.Equal(t, "http://"+addr, url)
			}
		})
	}
}

// An endpoint that answers without a PID cannot prove it is an unverifiable
// record's daemon; another daemon may have taken the endpoint.
func TestDiscoverSkipsUnverifiableRecordWithoutPingPID(t *testing.T) {
	setupKataEnv(t)
	helper, _ := startLongLivedTestProcess(t)
	_, addr := startMockDaemonPing(t, map[string]any{"ok": true, "service": "kata", "version": "test-version"})
	ns := writeUnverifiableRecord(t, helper.Process.Pid, addr, nil)

	_, ok, err := Discover(t.Context(), ns.DataDir)

	require.NoError(t, err)
	assert.False(t, ok)
}

func TestDiscoverStopsProbingAfterFirstLiveDaemon(t *testing.T) {
	tmp := setupKataEnv(t)

	// Two distinct alive PIDs: this process and a long-lived helper. Obtain
	// the helper first so each mock can report the PID of its own record;
	// whichever record sorts first is then a valid matching live daemon.
	helper, _ := startLongLivedTestProcess(t)
	var firstHits, secondHits atomic.Int32
	_, addr1 := startCountingPing(t, &firstHits, os.Getpid())
	_, addr2 := startCountingPing(t, &secondHits, helper.Process.Pid)
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, os.Getpid(), addr1))
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, helper.Process.Pid, addr2))

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)

	url, ok, err := Discover(t.Context(), ns.DataDir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Contains(t, []string{"http://" + addr1, "http://" + addr2}, url)

	total := firstHits.Load() + secondHits.Load()
	assert.Equal(t, int32(1), total,
		"Discover must stop probing after the first live record; an eager scan probes both")
}

// startCountingPing is startMockDaemonPing with a hit counter, for asserting
// that a scan short-circuits rather than probing every record. The ping
// payload reports the given pid so the response matches the runtime record
// that points at this server.
func startCountingPing(t *testing.T, hits *atomic.Int32, pid int) (url, addr string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "service": "kata", "version": "test-version", "pid": pid,
		})
	}))
	t.Cleanup(server.Close)
	return server.URL, strings.TrimPrefix(server.URL, "http://")
}

func mismatchedProcessIdentity(t *testing.T, identity kitdaemon.ProcessIdentity) kitdaemon.ProcessIdentity {
	t.Helper()
	encoded := string(identity)
	last := encoded[len(encoded)-1]
	replacement := byte('0')
	if last == replacement {
		replacement = '1'
	}
	return kitdaemon.ProcessIdentity(encoded[:len(encoded)-1] + string(replacement))
}

func TestEnsureRunningAutoStartsWhenRuntimePIDWasReused(t *testing.T) {
	tmp := setupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:               os.Getpid(),
		ProcessIdentity:   identity,
		ProcessIdentityV2: mismatchedProcessIdentity(t, identity),
		Address:           "unix://" + filepath.Join(tmp, "missing.sock"),
		StartedAt:         time.Now().UTC(),
	})
	require.NoError(t, err)
	restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://new-daemon")

	url, err := EnsureRunning(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "http://new-daemon", url)
	assert.Equal(t, 1, restore.startCalls)
}

func TestEnsureRunningAutoStartsWhenRuntimePIDIsDead(t *testing.T) {
	tmp := setupKataEnv(t)
	address := "unix://" + filepath.Join(tmp, "missing.sock")
	require.NoError(t, writeRuntimeRecordForPID(t, tmp, 1<<30, address))
	restore := patchEnsureHooks(t, currentVersionForEnsure(), "http://new-daemon")

	url, err := EnsureRunning(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "http://new-daemon", url)
	assert.Equal(t, 1, restore.startCalls)
}

// setupKataEnv points KATA_HOME and KATA_DB at a fresh temp dir so the test
// runs in isolation from any developer-local state. Returns the temp dir.
func setupKataEnv(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	return tmp
}

// startMockDaemonPing starts an httptest.Server that responds to
// /api/v1/ping with the given JSON payload and 404s every other path.
// Returns the full URL and the host:port address used in runtime records.
func startMockDaemonPing(t *testing.T, payload map[string]any) (url, addr string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(server.Close)
	return server.URL, strings.TrimPrefix(server.URL, "http://")
}

func compatibleEnsureDiscovery(address string) ensureDiscovery {
	return ensureDiscovery{
		Outcome: daemonScanCompatible,
		Daemon: liveDaemon{
			BaseURL: "http://" + address,
			Record:  kitdaemon.RuntimeRecord{Address: address},
		},
	}
}

func writeRuntimeRecord(t *testing.T, home, addr string) error {
	t.Helper()
	return writeRuntimeRecordForPID(t, home, os.Getpid(), addr)
}

func writeRuntimeRecordForPID(t *testing.T, home string, pid int, addr string) error {
	t.Helper()
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	if err := ns.EnsureDirs(); err != nil {
		return err
	}
	identity, _ := kitdaemon.ReadProcessIdentity(pid)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:               pid,
		ProcessIdentityV2: identity,
		Address:           addr,
		Metadata:          map[string]string{"db_path": filepath.Join(home, "kata.db")},
		StartedAt:         time.Now().UTC(),
	})
	return err
}

type ensurePatchState struct {
	stopCalls  int
	startCalls int
}

func patchEnsureHooks(t *testing.T, version, startedURL string) *ensurePatchState {
	t.Helper()
	state := &ensurePatchState{}
	origCurrent := currentVersionForEnsure
	origStop := stopRunningDaemonsForEnsure
	origStart := startDaemonForEnsure
	currentVersionForEnsure = func() string { return version }
	stopRunningDaemonsForEnsure = func(context.Context, string, string) error {
		state.stopCalls++
		return nil
	}
	startDaemonForEnsure = func(context.Context, string) (RunningDaemon, error) {
		state.startCalls++
		return remoteRunningDaemon(startedURL, false), nil
	}
	t.Cleanup(func() {
		currentVersionForEnsure = origCurrent
		stopRunningDaemonsForEnsure = origStop
		startDaemonForEnsure = origStart
	})
	return state
}

func TestEnsureRunningReplacesCapableDaemonInPlace(t *testing.T) {
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
	home := setupKataEnv(t)
	stageStorageSchema(t, filepath.Join(home, "kata.db"), db.CurrentSchemaVersion())
	_, addr := startMockDaemonPing(t, map[string]any{
		"ok": true, "service": "kata", "version": "v0.1.0", "pid": os.Getpid(),
	})
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, _ := kitdaemon.ReadProcessIdentity(os.Getpid())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: os.Getpid(), Address: addr, StartedAt: time.Now(),
		ProcessIdentityV2: identity,
		Metadata:          map[string]string{daemonruntime.RuntimeRestartExecutableKey: "1"},
	})
	require.NoError(t, err)
	state := patchEnsureHooks(t, "v0.2.0", "http://caller-started")
	original := RestartLocalDaemon
	t.Cleanup(func() { RestartLocalDaemon = original })
	requests := 0
	RestartLocalDaemon = func(_ context.Context, target *daemonruntime.Namespace, previous kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error) {
		requests++
		require.Equal(t, ns.DataDir, target.DataDir)
		require.Equal(t, os.Getpid(), previous.PID)
		path, err := (kitdaemon.RuntimeStore{Dir: target.DataDir}).LockPath()
		require.NoError(t, err)
		lock := flock.New(path)
		defer func() { require.NoError(t, lock.Close()) }()
		acquired, err := lock.TryLock()
		require.NoError(t, err)
		require.False(t, acquired, "start lock must remain held through replacement readiness")
		return kitdaemon.RuntimeRecord{Network: "tcp", Address: "127.0.0.1:27777"}, nil
	}

	url, err := EnsureRunning(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 1, requests, "older capable daemon must receive an in-place request")
	assert.Zero(t, state.stopCalls)
	assert.Zero(t, state.startCalls)
	assert.Equal(t, "http://127.0.0.1:27777", url)
}
