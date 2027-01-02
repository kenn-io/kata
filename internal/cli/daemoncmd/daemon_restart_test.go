package daemoncmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemonruntime"
)

func TestDaemonRestartPublishesReachableBrowserAddress(t *testing.T) {
	for _, listen := range []string{"127.0.0.1:0", "", "0.0.0.0:0"} {
		t.Run("listen="+listen, func(t *testing.T) {
			clitest.SetupKataEnv(t)
			for _, key := range []string{"KATA_SERVER", "KATA_DSN", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE", "PORT"} {
				t.Setenv(key, "")
			}
			if listen == "0.0.0.0:0" {
				t.Setenv("KATA_AUTH_TOKEN", "example-token")
				t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
			}
			t.Setenv("KATA_RESTART_FIXTURE", "1")
			exe := copyStartupFixtureExecutable(t)
			args := []string{"daemon", "start", "--foreground", "--no-auto-token"}
			if listen != "" {
				args = append(args, "--listen", listen)
			}
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			store := kitdaemon.RuntimeStore{Dir: ns.DataDir}
			start := func() (*exec.Cmd, kitdaemon.RuntimeRecord) {
				cmd := exec.Command(exe, args...) //nolint:noctx,gosec // fixture is stopped and waited below
				cmd.Env = os.Environ()
				require.NoError(t, cmd.Start())
				t.Cleanup(func() {
					if cmd.ProcessState != nil {
						return
					}
					records, _ := store.List()
					for _, rec := range records {
						_ = daemonruntime.SignalDaemonStop(rec, ns.DBHash)
					}
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				})
				var before kitdaemon.RuntimeRecord
				err := client.WaitForDaemonStartup(t.Context(), nil, 20*time.Second, nil, func(context.Context) (bool, error) {
					records, err := store.List()
					if err != nil || len(records) != 1 || records[0].Metadata["web_origin"] == "" {
						return false, nil
					}
					before = records[0]
					return true, nil
				})
				require.NoError(t, err)
				return cmd, before
			}
			cmd, first := start()
			requireBrowserAddressReachable(t, ns.DataDir, first)
			require.NoError(t, daemonruntime.SignalDaemonStop(first, ns.DBHash))
			require.NoError(t, cmd.Wait())
			// Shutdown must keep the saved port, or every restart would move the browser address.
			requireSavedBrowserPort(t, ns.DataDir, first)
			_, before := start()
			requireBrowserAddressReachable(t, ns.DataDir, before)
			after, err := requestDaemonRestart(t.Context(), ns, before, exe, nil)
			require.NoError(t, err)
			require.NotEqual(t, restartGeneration(before), restartGeneration(after))
			requireBrowserAddressReachable(t, ns.DataDir, after)
		})
	}
}

// Each launch may choose a new port if another process has taken the saved one.
// Address reuse is covered with a controlled listener in the HTTP server tests.
func requireBrowserAddressReachable(t *testing.T, dataDir string, rec kitdaemon.RuntimeRecord) {
	t.Helper()
	requireSavedBrowserPort(t, dataDir, rec)
	origin := rec.Metadata["web_origin"]
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/api/v1/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func requireSavedBrowserPort(t *testing.T, dataDir string, rec kitdaemon.RuntimeRecord) {
	t.Helper()
	origin := rec.Metadata["web_origin"]
	require.NotEmpty(t, origin)
	portFile := "daemon.port"
	if rec.Endpoint().IsUnix() {
		portFile = "web.port"
	} else if origin != "http://"+rec.Endpoint().Address {
		portFile = "local-web.port"
	}
	saved, err := os.ReadFile(filepath.Join(dataDir, portFile)) //nolint:gosec // test-owned runtime directory and fixed port filenames
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(origin, "http://"))
	require.NoError(t, err)
	require.Equal(t, port, strings.TrimSpace(string(saved)))
}

func TestDaemonPrimaryBindUsesCurrentSettings(t *testing.T) {
	for _, tc := range []struct {
		name, listen, publicOrigin string
		wantLocked                 bool
		want                       []string
	}{
		{"automatic", "127.0.0.1:0", "", true, []string{"127.0.0.1:12345", "127.0.0.1:0"}},
		{"fixed", "127.0.0.1:9999", "", false, []string{"127.0.0.1:9999"}},
		{"public origin", "127.0.0.1:0", "http://127.0.0.1:9999", false, []string{"127.0.0.1:0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			for _, key := range []string{"KATA_SERVER", "KATA_DSN", "KATA_AUTH_TOKEN", "PORT"} {
				t.Setenv(key, "")
			}
			if tc.publicOrigin != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[web]\npublic_origin = \""+tc.publicOrigin+"\"\n"), 0o600))
			}
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			require.NoError(t, os.WriteFile(filepath.Join(ns.DataDir, "daemon.port"), []byte("12345"), 0o600))
			dsn, err := config.KataDSN(t.Context())
			require.NoError(t, err)
			oldListen := listenPrimaryDaemon
			t.Cleanup(func() { listenPrimaryDaemon = oldListen })
			wantErr := errors.New("configured bind failed")
			var addresses []string
			listenPrimaryDaemon = func(_ context.Context, endpoint kitdaemon.Endpoint, _ ...kitdaemon.ListenOption) (net.Listener, error) {
				require.Equal(t, tc.wantLocked, daemonruntime.StoreOwnerLocked(daemonruntime.StoreOwnerLockPaths(ns.DataDir, dsn)))
				addresses = append(addresses, endpoint.Address)
				return nil, wantErr
			}
			var logs bytes.Buffer
			defer log.SetOutput(log.Writer())
			log.SetOutput(&logs)
			err = runDaemonProcess(t.Context(), tc.listen, false, true, false, nil, io.Discard)
			require.ErrorIs(t, err, wantErr)
			require.Equal(t, tc.want, addresses)
			if tc.name == "automatic" {
				assert.Contains(t, logs.String(), "could not reuse")
				assert.Contains(t, logs.String(), "127.0.0.1:12345")
			}
		})
	}
}

func stubDaemonExecutable(t *testing.T, resolve func() (string, error)) {
	t.Helper()
	original := resolveDaemonExecutable
	resolveDaemonExecutable = resolve
	t.Cleanup(func() { resolveDaemonExecutable = original })
}

func TestSelectRestartGeneration(t *testing.T) {
	first := kitdaemon.RuntimeRecord{PID: 9, StartedAt: time.Unix(1, 0)}
	second := kitdaemon.RuntimeRecord{PID: 10, StartedAt: time.Unix(2, 0)}
	got, err := selectRestartGeneration([]kitdaemon.RuntimeRecord{first, second}, restartGeneration(second))
	require.NoError(t, err)
	require.Equal(t, second, got)
	reused := kitdaemon.RuntimeRecord{PID: 9, StartedAt: time.Unix(2, 0)}
	_, err = selectRestartGeneration([]kitdaemon.RuntimeRecord{reused}, restartGeneration(first))
	require.ErrorContains(t, err, "no longer running")
}

func TestRestartLockDeadline(t *testing.T) {
	ordinary, cancelOrdinary := restartLockContext(t.Context(), "")
	defer cancelOrdinary()
	_, bounded := ordinary.Deadline()
	require.False(t, bounded)
	clitest.SetupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	release, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 34*time.Second)
		defer cancel()
		cmd := daemonRestartCmd()
		cmd.SetArgs([]string{"--generation", "123.456"})
		err := cmd.ExecuteContext(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, ctx.Err(), "restart lock must enforce its own deadline before the caller timeout")
	})
}

func TestNewDaemonRestart_UnresolvableExecutableDisablesRestart(t *testing.T) {
	stubDaemonExecutable(t, func() (string, error) { return "", errors.New("procfs unavailable") })
	var stderr bytes.Buffer
	restart := newDaemonRestart(&stderr)
	assert.Nil(t, restart, "startup must continue without automatic restart")
	assert.Contains(t, stderr.String(), "procfs unavailable")
	assert.Contains(t, stderr.String(), "automatic restart")
}

func TestNewDaemonRestart_MissingExecutableDisablesRestart(t *testing.T) {
	stubDaemonExecutable(t, func() (string, error) { return filepath.Join(t.TempDir(), "kata"), nil })
	var stderr bytes.Buffer
	assert.Nil(t, newDaemonRestart(&stderr))
	assert.Contains(t, stderr.String(), "automatic restart")
}

func TestNewDaemonRestart_EphemeralExecutableIsSilent(t *testing.T) {
	stubDaemonExecutable(t, os.Executable)
	var stderr bytes.Buffer
	assert.Nil(t, newDaemonRestart(&stderr), "test binaries never re-execute")
	assert.Empty(t, stderr.String())
}

func TestNewDaemonRestart_ResolvesSymlinkedExecutable(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "kata")
	require.NoError(t, os.WriteFile(target, []byte("#!/bin/sh\n"), 0o600))
	link := filepath.Join(dir, "kata-link")
	require.NoError(t, os.Symlink(target, link))
	stubDaemonExecutable(t, func() (string, error) { return link, nil })
	var stderr bytes.Buffer
	restart := newDaemonRestart(&stderr)
	require.NotNil(t, restart)
	// Windows temp dirs may carry 8.3 short names; resolve the expected path the same way.
	expected, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	assert.Equal(t, expected, restart.executable)
	assert.Empty(t, stderr.String())
}

func TestDaemonRestart_SignalFailureCleansRequest(t *testing.T) {
	dir := t.TempDir()
	rec := kitdaemon.RuntimeRecord{PID: 1 << 30, StartedAt: time.Now().UTC(), Metadata: map[string]string{daemonruntime.RuntimeRestartExecutableKey: "1"}}
	_, err := requestDaemonRestart(t.Context(), &daemonruntime.Namespace{DataDir: dir}, rec, "/installed/kata", nil)
	require.ErrorContains(t, err, "signal daemon pid")
	require.NoFileExists(t, restartRequestPath(dir, rec))
	replies, err := filepath.Glob(filepath.Join(dir, "restart-reply-*"))
	require.NoError(t, err)
	assert.Empty(t, replies)
}

func TestDaemonRestartAccept_RefusesUnavailableReplacementAndReplies(t *testing.T) {
	dir := t.TempDir()
	rec := kitdaemon.RuntimeRecord{PID: os.Getpid(), StartedAt: time.Now()}
	req := restartRequest{Executable: filepath.Join(dir, "missing-kata"), Reply: "restart-reply"}
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(restartRequestPath(dir, rec), payload, 0o600))
	reply := filepath.Join(dir, req.Reply)
	require.NoError(t, os.WriteFile(reply, nil, 0o600))
	restart := &daemonRestart{executable: "original-kata"}

	err = restart.accept(t.Context(), dir, rec)

	require.ErrorContains(t, err, "check replacement startup")
	assert.Equal(t, "original-kata", restart.executable)
	failure, err := os.ReadFile(reply) //nolint:gosec // test-owned reply under t.TempDir
	require.NoError(t, err)
	assert.Contains(t, string(failure), "check replacement startup")
}

// A newer client may send fields this daemon does not know. The daemon must
// still act on the fields it does know instead of refusing the request.
func TestDaemonRestartAccept_IgnoresFieldsFromNewerClients(t *testing.T) {
	dir := t.TempDir()
	rec := kitdaemon.RuntimeRecord{PID: os.Getpid(), StartedAt: time.Now()}
	executable := filepath.Join(dir, "missing-kata")
	payload, err := json.Marshal(map[string]any{
		"Executable": executable,
		"Reply":      "restart-reply",
		"Flags":      []string{},
		"FutureKey":  "set by a newer client",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(restartRequestPath(dir, rec), payload, 0o600))
	reply := filepath.Join(dir, "restart-reply")
	require.NoError(t, os.WriteFile(reply, nil, 0o600))
	restart := &daemonRestart{executable: "original-kata"}

	err = restart.accept(t.Context(), dir, rec)

	require.ErrorContains(t, err, "check replacement startup")
	// The exec error quotes the path, which doubles Windows separators, so
	// match the requested file name rather than the full path.
	require.ErrorContains(t, err, filepath.Base(executable))
	failure, err := os.ReadFile(reply) //nolint:gosec // test-owned reply under t.TempDir
	require.NoError(t, err)
	assert.Contains(t, string(failure), "check replacement startup")
}

func TestDaemonArgs(t *testing.T) {
	original := os.Args
	t.Cleanup(func() { os.Args = original })
	os.Args = []string{"kata", "daemon", "start", "--foreground", "--listen", "127.0.0.1:7777", "--insecure-readonly", "--no-auto-token=false", "--"}
	overrides := []string{"--listen=127.0.0.1:8888", "--insecure-readonly=false", "--no-auto-token=true"}
	want := []string{"daemon", "start", "--foreground", "--listen=127.0.0.1:8888", "--insecure-readonly=false", "--no-auto-token=true", "--"}
	args := daemonArgs(overrides...)
	assert.Equal(t, want, args)
	os.Args = append([]string{"kata"}, args...)
	assert.Equal(t, want, daemonArgs(overrides...))
}

func TestDaemonRestartExec_ReportsExecFailureToWaitingCaller(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(ns.DataDir, 0o700))
	reply := filepath.Join(ns.DataDir, "restart-reply-caller")
	require.NoError(t, os.WriteFile(reply, nil, 0o600))
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	restart := &daemonRestart{executable: filepath.Join(t.TempDir(), "missing-kata"), reply: filepath.Base(reply)}
	restart.requested.Store(true)

	synctest.Test(t, func(t *testing.T) {
		previous := kitdaemon.RuntimeRecord{PID: os.Getpid(), ProcessIdentityV2: identity, StartedAt: time.Now()}
		result := make(chan error, 1)
		go func() {
			_, err := waitForDaemonReplacement(t.Context(), kitdaemon.RuntimeStore{Dir: ns.DataDir}, previous, reply)
			result <- err
		}()
		synctest.Wait()

		execErr := restart.exec(t.Context())

		require.ErrorContains(t, execErr, "restart daemon")
		require.ErrorContains(t, <-result, errors.Unwrap(execErr).Error(), "the waiting caller must see the exec error")
	})
}

// Callers append the daemon log's path to this error, so the check's trailing
// newline must not reach it.
func TestValidateDaemonReplacementTrimsCheckOutput(t *testing.T) {
	previous := runReplacementCheck
	t.Cleanup(func() { runReplacementCheck = previous })
	runReplacementCheck = func(context.Context, string, []string) ([]byte, error) {
		return []byte("kata: storage is read-only\n"), errors.New("exit status 1")
	}

	err := validateDaemonReplacement(t.Context(), "kata", nil)

	require.EqualError(t, err, "check replacement startup: exit status 1: kata: storage is read-only")

	runReplacementCheck = func(context.Context, string, []string) ([]byte, error) {
		return nil, errors.New("signal: killed")
	}
	require.EqualError(t, validateDaemonReplacement(t.Context(), "kata", nil), "check replacement startup: signal: killed")
}

func TestDaemonRestartAccept_WaitsForSlowReplacementCheck(t *testing.T) {
	previous := runReplacementCheck
	t.Cleanup(func() { runReplacementCheck = previous })
	// A freshly installed binary can take several seconds to start, for
	// example while a scanner inspects it.
	runReplacementCheck = func(ctx context.Context, _ string, _ []string) ([]byte, error) {
		select {
		case <-time.After(6 * time.Second):
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		rec := kitdaemon.RuntimeRecord{PID: os.Getpid(), StartedAt: time.Now()}
		payload, err := json.Marshal(restartRequest{Executable: "slow-kata", Reply: "restart-reply"})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(restartRequestPath(dir, rec), payload, 0o600))
		reply := filepath.Join(dir, "restart-reply")
		require.NoError(t, os.WriteFile(reply, nil, 0o600))
		restart := &daemonRestart{executable: "original-kata"}

		require.NoError(t, restart.accept(t.Context(), dir, rec))

		assert.Equal(t, "slow-kata", restart.executable)
		failure, err := os.ReadFile(reply) //nolint:gosec // test-owned reply under t.TempDir
		require.NoError(t, err)
		assert.Empty(t, failure)
	})
}

func TestRestartLocalDaemon_UnresolvableExecutableKeepsCallerStderrQuiet(t *testing.T) {
	stubDaemonExecutable(t, func() (string, error) { return "", errors.New("procfs unavailable") })
	read, write, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = write
	t.Cleanup(func() { os.Stderr = original })

	_, restartErr := client.RestartLocalDaemon(t.Context(), &daemonruntime.Namespace{DataDir: t.TempDir()}, kitdaemon.RuntimeRecord{PID: 1 << 30})

	os.Stderr = original
	require.NoError(t, write.Close())
	stderr, err := io.ReadAll(read)
	require.NoError(t, err)
	require.ErrorContains(t, restartErr, "cannot resolve installed executable")
	assert.Empty(t, string(stderr), "a CLI command must not print the daemon's startup diagnostic")
}

func TestDaemonRestart_RemovesAbandonedRestartFiles(t *testing.T) {
	dir := t.TempDir()
	abandoned := []string{"restart-reply-abandoned", "restart-reply-abandoned.pid", "restart.4242.1700000000000000000"}
	for _, name := range abandoned {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	log := filepath.Join(dir, "daemon.log")
	require.NoError(t, os.WriteFile(log, nil, 0o600))
	rec := kitdaemon.RuntimeRecord{PID: 1 << 30, StartedAt: time.Now().UTC(), Metadata: map[string]string{daemonruntime.RuntimeRestartExecutableKey: "1"}}

	_, err := requestDaemonRestart(t.Context(), &daemonruntime.Namespace{DataDir: dir}, rec, "/installed/kata", nil)

	require.ErrorContains(t, err, "signal daemon pid")
	for _, name := range abandoned {
		assert.NoFileExists(t, filepath.Join(dir, name), "the caller holds the start lock, so earlier restart files are abandoned")
	}
	assert.FileExists(t, log)
}

func TestDaemonRestartWatch_IdleDeadlineDuringValidationKeepsRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleExpired := make(chan struct{})
		idle := httpd.NewIdleController(time.Second, func() { close(idleExpired) })
		idle.Start()
		sigs := make(chan os.Signal, 1)
		sigs <- os.Interrupt
		triggered := false
		validate := func() error {
			time.Sleep(5 * time.Second)
			select {
			case <-idleExpired:
				return errors.New("idle shutdown canceled the replacement check")
			default:
				return nil
			}
		}
		restart := &daemonRestart{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			// Daemon shutdown stops idle admission, as the trigger does here.
			restart.watch(ctx, sigs, idle, validate, log.New(io.Discard, "", 0), func() {
				triggered = true
				idle.Stop()
			})
		}()
		time.Sleep(10 * time.Second)
		cancel()
		<-done

		assert.True(t, triggered, "accepted restart must trigger shutdown")
		assert.True(t, restart.requested.Load(), "accepted restart must be recorded")
		select {
		case <-idleExpired:
			t.Fatal("idle shutdown fired while the restart was being validated")
		default:
		}
	})
}

func TestDaemonRestartWatch_RefusalReleasesIdleHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleExpired := make(chan struct{})
		idle := httpd.NewIdleController(time.Second, func() { close(idleExpired) })
		idle.Start()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sigs := make(chan os.Signal, 1)
		sigs <- os.Interrupt
		done := make(chan struct{})
		go func() {
			defer close(done)
			(&daemonRestart{}).watch(ctx, sigs, idle, func() error { return errors.New("refused") }, log.New(io.Discard, "", 0), func() {})
		}()

		time.Sleep(2 * time.Second)
		select {
		case <-idleExpired:
		default:
			t.Fatal("a refused restart must not keep the daemon from idling")
		}
		cancel()
		<-done
	})
}

func TestDaemonRestart_ReportsShutdownFailureToWaitingCaller(t *testing.T) {
	dir := t.TempDir()
	reply := filepath.Join(dir, "restart-reply-caller")
	require.NoError(t, os.WriteFile(reply, nil, 0o600))
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	restart := &daemonRestart{dir: dir, reply: filepath.Base(reply)}
	restart.requested.Store(true)

	synctest.Test(t, func(t *testing.T) {
		previous := kitdaemon.RuntimeRecord{PID: os.Getpid(), ProcessIdentityV2: identity, StartedAt: time.Now()}
		result := make(chan error, 1)
		go func() {
			_, err := waitForDaemonReplacement(t.Context(), kitdaemon.RuntimeStore{Dir: dir}, previous, reply)
			result <- err
		}()
		synctest.Wait()

		restart.reportShutdownFailure(errors.New("background workers did not stop within 25s"))

		require.ErrorContains(t, <-result, "background workers did not stop within 25s")
	})
}
