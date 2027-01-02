package daemoncmd

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/rootbridge"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kata/internal/version"
)

func TestDaemonStatus_NoDaemonReportsAbsent(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	out, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
	assert.Equal(t, "Selected daemon: local_stopped (source: local runtime)\nNo kata daemon is running in the current KATA_HOME.\n", string(out))
}

func TestDaemonStatus_HumanUnreachableDoesNotRepeatError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		canceled bool
		hint     string
	}{
		{"refused", false, "hint: Wait during startup or migration. If the daemon is stuck, recheck the PID and endpoint before stopping it."},
		{"canceled", true, "hint: inspect the selected process and its credentials; do not switch databases"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Chdir(t.TempDir())
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_SERVER", "")
			ctx := t.Context()
			var address string
			var probes atomic.Int32
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/v1/ping" {
						http.NotFound(w, r)
						return
					}
					if probes.Add(1) == 2 {
						cancel()
						return
					}
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":"v1.2.3","pid":%d}`, os.Getpid())
				}))
				t.Cleanup(server.Close)
				address = strings.TrimPrefix(server.URL, "http://")
			} else {
				listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				address = listener.Addr().String()
				require.NoError(t, listener.Close())
			}
			require.NoError(t, clitest.WriteRuntimeFor(home, address))

			stdout, stderr, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "status")
			if tc.canceled {
				assert.Equal(t, int32(2), probes.Load())
			}
			assert.Equal(t, cli.ExitDaemonUnavail, cli.ExitCodeForErr(err, true))
			assert.Contains(t, stdout, "Selected daemon: local_unreachable")
			assert.NotContains(t, stderr, "kata: ")
			assert.NotContains(t, stderr, "local_unreachable")
			assert.Contains(t, stderr, tc.hint)
		})
	}
}

func TestDaemonStatusReadinessExit(t *testing.T) {
	for _, mode := range []string{"human", "json", "agent"} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ready=%t", mode, ready), func(t *testing.T) {
				clitest.ResetFlags(t)
				clitest.SetupKataEnv(t)
				t.Chdir(t.TempDir())
				t.Setenv("KATA_DSN", "")
				t.Setenv("KATA_SERVER", "")
				if ready {
					addr, cleanup := realdaemon.PipeServer(t)
					t.Cleanup(cleanup)
					t.Setenv("KATA_SERVER", "http://"+addr)
				}
				args := []string{"daemon", "status"}
				if mode != "human" {
					args = append(args, "--"+mode)
				}
				stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
				state := "local_stopped"
				if ready {
					state = "ready"
					require.NoError(t, err, "a ready selected remote does not require current-home processes")
					assert.Empty(t, stderr)
				} else {
					assert.Equal(t, cli.KindDaemonUnavail, clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail).Kind)
					assert.NotEmpty(t, stderr)
				}
				switch mode {
				case "json":
					var status daemonStatusOutput
					require.NoError(t, json.Unmarshal([]byte(stdout), &status), "stdout stays one JSON document")
					require.NotNil(t, status.Selected)
					assert.Equal(t, state, status.Selected.State)
					assert.Empty(t, status.Daemons)
				case "agent":
					assert.True(t, strings.HasPrefix(stdout, "OK daemon status=stopped selected_state="+state+" "), stdout)
					if !ready {
						assert.Contains(t, stderr, "ERR status daemon_unavailable: local_stopped:")
					}
				default:
					assert.Contains(t, stdout, "Selected daemon: "+state+" ")
					assert.Contains(t, stdout, "No kata daemon is running in the current KATA_HOME.")
				}
			})
		}
	}
}

func TestDaemonStatusMalformedServerURLExitsInternal(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_SERVER", "ht!tp://daemon.example")

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")

	require.Error(t, err)
	assert.Equal(t, cli.ExitInternal, cli.ExitCodeForErr(err, true))
	assert.Contains(t, stdout, "selected_state=selection_error ")
	assert.Contains(t, stderr, "ERR status internal: KATA_SERVER")
}

func TestDaemonLocate_JSONReportsConfiguredRemoteWithoutSecrets(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	t.Setenv("KATA_SERVER", "http://"+addr)
	t.Setenv("KATA_AUTH_TOKEN", "secret-that-must-not-be-emitted")

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "locate", "--json")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Source         string `json:"source"`
		Kind           string `json:"kind"`
		Network        string `json:"network"`
		Scheme         string `json:"scheme"`
		Address        string `json:"address"`
		RequestBaseURL string `json:"request_base_url"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "configured", got.Source)
	assert.Equal(t, "remote", got.Kind)
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "http", got.Scheme)
	assert.Equal(t, "http://"+addr, got.Address)
	assert.Equal(t, "http://"+addr, got.RequestBaseURL)
	assert.NotContains(t, string(out), "secret-that-must-not-be-emitted")
}

func TestDaemonLocate_JSONReportsNamedRemoteWithoutCatalogToken(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	t.Setenv("KATA_EXAMPLE_REMOTE_TOKEN", "catalog-secret-that-must-not-be-emitted")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`
[[daemon]]
name = "example-remote"
url = "http://%s"
allow_insecure = true
token_env = "KATA_EXAMPLE_REMOTE_TOKEN"
`, addr)), 0o600))

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(),
		"--daemon", "example-remote", "daemon", "locate", "--json")

	var got daemonLocateOutput
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, "daemon_flag", got.Source)
	assert.Equal(t, "remote", got.Kind)
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "http", got.Scheme)
	assert.Equal(t, "http://"+addr, got.Address)
	assert.NotContains(t, string(out), "catalog-secret-that-must-not-be-emitted")
}

func TestDaemonLocate_JSONReportsNamedLocalEntryAsDaemonFlag(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	require.NoError(t, clitest.WriteRuntimeFor(home, addr))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "example-local"
local = true
`), 0o600))

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(),
		"--daemon", "example-local", "daemon", "locate", "--json")

	var got daemonLocateOutput
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, "daemon_flag", got.Source)
	assert.Equal(t, "local", got.Kind)
	assert.Equal(t, "http://"+addr, got.RequestBaseURL)
}

// An unset shell variable must not make a command act on the default daemon.
// The home is empty, so a regression has no daemon to stop.
func TestBlankDaemonFlagIsRefused(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	for _, command := range []string{"daemon stop", "daemon locate"} {
		for _, name := range []string{"", "  "} {
			args := append([]string{"--daemon", name}, strings.Fields(command)...)
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Contains(t, ce.Message, "--daemon must not be empty")
		}
	}
}

func TestDaemonLocate_JSONReportsActiveRemoteWithoutResolvingCatalogToken(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	t.Setenv("KATA_MISSING_REMOTE_TOKEN", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`
active_daemon = "example-remote"

[[daemon]]
name = "example-remote"
url = "http://%s"
allow_insecure = true
token_env = "KATA_MISSING_REMOTE_TOKEN"
`, addr)), 0o600))

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "locate", "--json")

	var got daemonLocateOutput
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, "configured", got.Source)
	assert.Equal(t, "remote", got.Kind)
	assert.Equal(t, "http://"+addr, got.Address)
}

func TestDaemonLocate_ErrorRedactsConfiguredURLUserInfo(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "http://fixture-user:fixture-secret@127.0.0.1:7777")

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate")

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "fixture-user")
	assert.NotContains(t, err.Error(), "fixture-secret")
	assert.NotContains(t, stderr, "fixture-user")
	assert.NotContains(t, stderr, "fixture-secret")
}

func TestDaemonLocate_ErrorRedactsMalformedConfiguredURLUserInfo(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "http://fixture-user:fixture-secret@127.0.0.1:bad")

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate")

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "fixture-user")
	assert.NotContains(t, err.Error(), "fixture-secret")
	assert.NotContains(t, stderr, "fixture-user")
	assert.NotContains(t, stderr, "fixture-secret")
}

func TestDaemonLocate_ErrorRedactsConfiguredURLPathQueryAndFragment(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "http://public.example/secret-path?token=secret-query#secret-fragment")

	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate")

	require.Error(t, err)
	for _, secret := range []string{"secret-path", "secret-query", "secret-fragment"} {
		assert.NotContains(t, err.Error(), secret)
		assert.NotContains(t, stderr, secret)
	}
}

func TestDaemonLocate_JSONReportsLocalTCPConfigAddress(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	require.NoError(t, clitest.WriteRuntimeFor(home, addr))

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "locate", "--json")

	var got daemonLocateOutput
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, "local_default", got.Source)
	assert.Equal(t, "local", got.Kind)
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "http", got.Scheme)
	assert.Equal(t, addr, got.Address)
	assert.Equal(t, "http://"+addr, got.RequestBaseURL)
}

func TestDaemonLocate_JSONReportsLocalUnixConfigAddress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are unavailable on Windows")
	}
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "1")
	// Keep the socket path below the platform limit while retaining a space.
	socketDir, err := os.MkdirTemp("", "socket dir-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(socketDir)) })
	socketPath := filepath.Join(socketDir, "kata.sock")
	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "kata", "version": version.Version})
	})
	go func() { _ = http.Serve(listener, mux) }() //nolint:gosec // test-only Unix socket

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: os.Getpid(), Network: "unix", Address: socketPath,
	})
	require.NoError(t, err)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "locate", "--json")

	var got daemonLocateOutput
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, "local_default", got.Source)
	assert.Equal(t, "local", got.Kind)
	assert.Equal(t, "unix", got.Network)
	assert.Equal(t, "http", got.Scheme)
	assert.Equal(t, "unix://"+socketPath, got.Address)
	assert.Empty(t, got.RequestBaseURL)

	agent := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "locate")
	assert.Equal(t,
		"OK daemon source=local_default kind=local network=unix scheme=http address="+
			cli.AgentValue("unix://"+socketPath)+"\n",
		string(agent))
}

func TestDaemonLocate_HumanAndAgentOutput(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	t.Setenv("KATA_SERVER", "http://"+addr)

	human := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "locate")
	assert.Equal(t, "http://"+addr+"\n", string(human))

	agent := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "locate")
	assert.Equal(t,
		"OK daemon source=configured kind=remote network=tcp scheme=http address=http://"+addr+
			" request_base_url=http://"+addr+"\n",
		string(agent))
}

func TestDaemonLocate_HelpDocumentsResolutionOrder(t *testing.T) {
	root := clitest.NewRootCmd()
	cmd, _, err := root.Find([]string{"daemon", "locate"})
	require.NoError(t, err)

	wantInOrder := []string{
		"--daemon", "KATA_SERVER", ".kata.local.toml", "active_daemon", "local daemon",
	}
	last := -1
	for _, want := range wantInOrder {
		index := strings.Index(cmd.Long, want)
		assert.Greater(t, index, last, "%q should follow the prior resolution source", want)
		last = index
	}
	assert.Contains(t, cmd.Long, "unix:///path")
	assert.Contains(t, cmd.Long, "host:port")
	assert.Contains(t, cmd.Long, "never includes authentication credentials")
}

func TestDaemonStatus_HumanReportsLifecycleDetails(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	started := time.Now().Add(-52*time.Minute - 33*time.Second)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity,
		PID:               os.Getpid(),
		Network:           "tcp",
		Address:           "127.0.0.1:7777",
		Version:           "v-test-status",
		StartedAt:         started,
		Metadata:          map[string]string{"web_origin": "http://127.0.0.1:28888"},
	})
	require.NoError(t, err)

	out, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")

	assert.Contains(t, out, "kata running at http://127.0.0.1:7777\n")
	assert.Contains(t, out, "  web UI:  http://127.0.0.1:28888\n")
	assert.Contains(t, out, "  pid:     "+strconv.Itoa(os.Getpid())+"\n")
	assert.Contains(t, out, "  version: v-test-status\n")
	assert.Regexp(t, `(?m)^  uptime:  52m3[3-4]s$`, out)
}

func TestDaemonStatus_HumanReportsUnreachableReason(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	address := strings.TrimPrefix(server.URL, "http://")

	require.NoError(t, clitest.WriteRuntimeFor(home, address))

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
	assert.Equal(t, cli.KindDaemonUnavail, clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail).Kind)

	_, reason, ok := strings.Cut(out, "  reason: ")
	require.True(t, ok)
	reason, _, _ = strings.Cut(reason, "\n")
	assert.NotContains(t, reason, "daemon pid "+strconv.Itoa(os.Getpid()))
	assert.NotContains(t, reason, address)
	assert.Contains(t, reason, "daemon ping returned 503")
}

func TestDaemonStatusAutoStarted(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	store := kitdaemon.RuntimeStore{Dir: ns.DataDir}
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	_, err = store.Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity,
		PID:               os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777",
		Metadata: map[string]string{"autostart": "1"},
	})
	require.NoError(t, err)

	agent, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	assert.Contains(t, agent, " auto_started=true")

	child := startSleepProcess(t)
	_, err = store.Write(kitdaemon.RuntimeRecord{
		PID: child.Process.Pid, Network: "tcp", Address: "127.0.0.1:7778",
	})
	require.NoError(t, err)
	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	var got struct {
		Daemons []struct {
			PID         int   `json:"pid"`
			AutoStarted *bool `json:"auto_started"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got.Daemons, 2)
	for _, d := range got.Daemons {
		if d.PID == os.Getpid() {
			require.NotNil(t, d.AutoStarted)
			assert.True(t, *d.AutoStarted)
		} else {
			assert.Equal(t, child.Process.Pid, d.PID)
			assert.Nil(t, d.AutoStarted)
		}
	}
	human, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
	assert.Contains(t, human, "  pid:     "+strconv.Itoa(os.Getpid())+"\n  started: automatically by a kata command\n")
	assert.Equal(t, 1, strings.Count(human, "  started: automatically by a kata command\n"))
	agent, _, _ = clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	assert.True(t, strings.HasPrefix(agent, "OK daemon status=running "), agent)
	assert.NotContains(t, agent, "auto_started=")
}

func TestDaemonStatusSocketActivation(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity,
		PID:               os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777",
		Metadata: map[string]string{daemonruntime.RuntimeSocketActivationKey: "systemd"},
	})
	require.NoError(t, err)

	agent, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	assert.Contains(t, agent, " socket_activation=systemd")
	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	var got struct {
		Daemons []struct {
			SocketActivation string `json:"socket_activation"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got.Daemons, 1)
	assert.Equal(t, "systemd", got.Daemons[0].SocketActivation)
	human, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
	assert.Contains(t, human, "  pid:     "+strconv.Itoa(os.Getpid())+"\n  managed: systemd socket activation\n")
}

func TestDaemonStatus_JSONReportsDaemonsWithVersion(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	started := time.Date(2026, 5, 4, 1, 2, 3, 0, time.UTC)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity,
		PID:               os.Getpid(),
		Network:           "unix",
		Address:           "/tmp/kata-test.sock",
		Metadata: map[string]string{
			"db_path":    filepath.Join(tmp, "kata.db"),
			"web_origin": "http://127.0.0.1:28888",
		},
		Version:   "v-test-status",
		StartedAt: started,
	})
	require.NoError(t, err)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	out := []byte(stdout)

	var got struct {
		KataAPIVersion int `json:"kata_api_version"`
		Daemons        []struct {
			PID       int    `json:"pid"`
			Version   string `json:"version"`
			Address   string `json:"address"`
			WebURL    string `json:"web_url"`
			DBPath    string `json:"db_path"`
			StartedAt string `json:"started_at"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Equal(t, 1, got.KataAPIVersion)
	require.Len(t, got.Daemons, 1)
	assert.Equal(t, os.Getpid(), got.Daemons[0].PID)
	assert.Equal(t, "v-test-status", got.Daemons[0].Version)
	assert.Equal(t, "unix:///tmp/kata-test.sock", got.Daemons[0].Address)
	assert.Equal(t, "http://127.0.0.1:28888", got.Daemons[0].WebURL)
	assert.Equal(t, filepath.Join(tmp, "kata.db"), got.Daemons[0].DBPath)
	assert.Equal(t, started.Format(time.RFC3339), got.Daemons[0].StartedAt)
}

func TestDaemonStatus_JSONReportsDBPathFromKitRuntimeMetadata(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	started := time.Date(2026, 5, 4, 1, 2, 3, 0, time.UTC)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity,
		PID:               os.Getpid(),
		Network:           "unix",
		Address:           "/tmp/kata-test.sock",
		Service:           "kata",
		Version:           "v-test-status",
		StartedAt:         started,
		Metadata: map[string]string{
			"db_path": filepath.Join(tmp, "kata.db"),
		},
	})
	require.NoError(t, err)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	out := []byte(stdout)

	var got struct {
		Daemons []struct {
			DBPath string `json:"db_path"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Daemons, 1)
	assert.Equal(t, filepath.Join(tmp, "kata.db"), got.Daemons[0].DBPath)
}

func TestDaemonStatus_JSONReportsEmptyDaemonList(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	out := []byte(stdout)

	var got struct {
		KataAPIVersion int            `json:"kata_api_version"`
		Daemons        jsontext.Value `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.JSONEq(t, "[]", string(got.Daemons))
}

func TestDaemonStatus_JSONDegradesOnNonPrivateRuntimeDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	require.NoError(t, os.Chmod(ns.DataDir, 0o755)) //nolint:gosec // Deliberately non-private regression fixture.

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	assert.Equal(t, cli.KindDaemonUnavail, clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail).Kind)
	var got struct {
		Daemons  []json.RawMessage `json:"daemons"`
		Selected struct {
			State string `json:"state"`
		} `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Empty(t, got.Daemons)
	assert.Equal(t, "local_unreachable", got.Selected.State)
}

func TestDaemonStatus_AgentReportsStopped(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	out := []byte(stdout)
	assert.Equal(t, "OK daemon status=stopped selected_state=local_stopped selected_profile=\"\"\n", string(out))
}

func TestDaemonStatus_IgnoresRuntimeRecordWhosePIDWasReused(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeReusedRuntimePID(t, tmp, child.Process.Pid)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	out := []byte(stdout)

	assert.Equal(t, "OK daemon status=stopped selected_state=local_stopped selected_profile=\"\"\n", string(out))
}

// Discovery can select a daemon whose identity this process cannot check, so
// status must list it too; daemon controls still skip it.
func TestDaemonStatus_ListsUnverifiableRecord(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeUnknownRuntimePID(t, child.Process.Pid)

	stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	out := []byte(stdout)

	var got struct {
		Daemons []struct {
			PID int `json:"pid"`
		} `json:"daemons"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Daemons, 1)
	assert.Equal(t, child.Process.Pid, got.Daemons[0].PID)
}

func TestDaemonStatus_AgentReportsWebURL(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777",
		Metadata: map[string]string{"web_origin": "http://127.0.0.1:28888"},
	})
	require.NoError(t, err)

	stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
	out := []byte(stdout)
	assert.True(t, strings.HasPrefix(string(out), "OK daemon status=running web_url=http://127.0.0.1:28888 selected_state=local_unreachable selected_profile=\"\" message="))
	cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	assert.Contains(t, cliErr.Message, "unreachable")
	if runtime.GOOS != "windows" {
		assert.Contains(t, cliErr.Hint, fmt.Sprint(os.Getpid()))
	}
}

func TestDaemonStatusReportsMCPState(t *testing.T) {
	for _, state := range []string{"serving", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.SetupKataEnv(t)
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
				PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777",
				Metadata: map[string]string{"mcp": state},
			})
			require.NoError(t, err)

			var got struct {
				Daemons []struct {
					MCP string `json:"mcp"`
				} `json:"daemons"`
			}
			stdout, _, _ := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			require.Len(t, got.Daemons, 1)
			assert.Equal(t, state, got.Daemons[0].MCP)
			clitest.ResetFlags(t)
			stdout, _, _ = clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
			assert.Contains(t, stdout, " mcp="+state+" ")
			clitest.ResetFlags(t)
			stdout, _, _ = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
			assert.Contains(t, stdout, "  MCP:     "+state+"\n")
		})
	}
}

func TestRuntimeRecordRedactsPostgresDSN(t *testing.T) {
	// Build the runtime-record DBPath the way the daemon does and assert the
	// password is hidden. Direct unit test on the assembly function avoids
	// spinning up the daemon.
	dsn := "postgres://user:SECRET@db.example.com:5432/kata?sslmode=require" //nolint:gosec // fixture
	got := redactRuntimeDSN(dsn)
	assert.NotContains(t, got, "SECRET")
	assert.Contains(t, got, "db.example.com")
	// Mutation guard: the raw DSN really does contain the secret.
	assert.Contains(t, dsn, "SECRET")
}

func TestDaemonServesHealthFromPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	ctx := t.Context()
	dsn, cleanup := pgenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	t.Setenv("KATA_DSN", dsn)

	orig := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client {
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = orig })

	daemonCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithListen(daemonCtx, "127.0.0.1:0", false, false)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	runtimeRecord := waitForRuntimeRecord(t, runtimePath, nil)

	client := &http.Client{Timeout: 2 * time.Second}
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtimeRecord.Address+"/api/v1/health", nil)
	require.NoError(t, reqErr)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var health struct {
		OK            bool   `json:"ok"`
		DBPath        string `json:"db_path"`
		SchemaVersion int    `json:"schema_version"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&health))
	wantIdentity, err := config.CanonicalDSNIdentity(dsn)
	require.NoError(t, err)
	assert.True(t, health.OK)
	assert.Equal(t, db.CurrentSchemaVersion(), health.SchemaVersion)
	assert.Equal(t, wantIdentity, health.DBPath)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+runtimeRecord.Address+"/api/v1/projects",
		bytes.NewBufferString(`{"name":"postgres-daemon","actor":"user-a"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	createdResponse, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = createdResponse.Body.Close() }()
	assert.Equal(t, http.StatusOK, createdResponse.StatusCode)
	var created struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		Created bool `json:"created"`
	}
	require.NoError(t, json.NewDecoder(createdResponse.Body).Decode(&created))
	assert.True(t, created.Created)
	assert.Equal(t, "postgres-daemon", created.Project.Name)
}

func TestRuntimeRecordKeepsSQLitePath(t *testing.T) {
	got := redactRuntimeDSN("/var/lib/kata/kata.db")
	assert.Equal(t, "/var/lib/kata/kata.db", got)
}

func TestRuntimeRecordPassesThroughSQLiteSchemeDSN(t *testing.T) {
	// A sqlite:// URL has no credential to redact; the helper must not
	// mangle it. RedactDSN already preserves the userinfo-free form, so
	// the round-trip is identity.
	got := redactRuntimeDSN("sqlite:///var/lib/kata/kata.db")
	assert.Equal(t, "sqlite:///var/lib/kata/kata.db", got)
}

func TestDaemonStart_RuntimeRecordSerializesUnixAddressAsURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("default daemon endpoint is TCP on Windows")
	}
	ns, got := readRuntimeRecordFromStartedDaemon(t, "")

	assert.Equal(t, "unix", got.Network)
	assert.Equal(t, "unix://"+filepath.Join(ns.SocketDir, "daemon.sock"), got.Address)
}

func TestDaemonStart_RuntimeRecordSerializesTCPAddressAsHostPort(t *testing.T) {
	ns, got := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:00")
	assert.NotEqual(t, "127.0.0.1:00", got.Address)

	host, port, err := net.SplitHostPort(got.Address)
	require.NoError(t, err)
	assert.Equal(t, "tcp", got.Network)
	assert.Equal(t, "127.0.0.1", host)
	assert.NotEqual(t, "0", port)
	assert.NotContains(t, got.Address, "://")

	saved, err := os.ReadFile(filepath.Join(ns.DataDir, "daemon.port"))
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(string(saved)), port)
}

func TestAutostartDaemonPublishesRuntimeThenExitsAfterIdleTimeout(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	t.Setenv("KATA_AUTOSTART_IDLE_TIMEOUT", "10s")
	var configuredIdle time.Duration
	runtimeSeen := make(chan struct{})
	origIdle := newDaemonIdleController
	newDaemonIdleController = func(timeout time.Duration, onIdle func()) *httpd.IdleController {
		configuredIdle = timeout
		// Hold the idle exit until the runtime record is observed, so a slow runner can't skip past it.
		return origIdle(time.Second, func() {
			select {
			case <-runtimeSeen:
			case <-time.After(5 * time.Second):
			}
			onIdle()
		})
	}
	t.Cleanup(func() { newDaemonIdleController = origIdle })

	done := startTestDaemonWithListen(t, "")

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	waitForRuntimeRecord(t, runtimePath, nil)
	close(runtimeSeen)

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("auto-started daemon did not exit after its idle timeout")
	}
	assert.Equal(t, 10*time.Second, configuredIdle)
	_, err = os.Stat(runtimePath)
	require.ErrorIs(t, err, os.ErrNotExist, "idle exit left a discoverable runtime record")
}

func useShortRuntimeDir(t *testing.T) {
	t.Helper()
	// Short, to stay within the Unix socket path limit.
	runtimeDir, err := os.MkdirTemp("", "kata-rt-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(runtimeDir)) })
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
}

func TestDaemonRestrictsUnixSocketToOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows daemons listen on TCP")
	}
	useShortRuntimeDir(t)

	// Leave the socket as umask 022 would, without changing the process umask.
	originalListen := listenPrimaryDaemon
	listenPrimaryDaemon = func(ctx context.Context, endpoint kitdaemon.Endpoint, opts ...kitdaemon.ListenOption) (net.Listener, error) {
		ln, err := kitdaemon.Listen(ctx, endpoint, opts...)
		if err != nil {
			return nil, err
		}
		return ln, os.Chmod(endpoint.Address, 0o755) //nolint:gosec // the permissive mode under test
	}
	t.Cleanup(func() { listenPrimaryDaemon = originalListen })

	ns, _ := readRuntimeRecordFromStartedDaemon(t, "")

	info, err := os.Stat(filepath.Join(ns.SocketDir, "daemon.sock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestDaemonDoesNotPublishRuntimeBeforeEmbeddingInitializationCompletes(t *testing.T) {
	clitest.ResetFlags(t)
	useShortRuntimeDir(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://127.0.0.1:1"
model = "example-model"
`), 0o600))

	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client {
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	originalOpen := openEmbeddingVectorIndex
	initializing := make(chan struct{})
	releaseInitialization := make(chan struct{})
	var releaseOnce sync.Once
	openEmbeddingVectorIndex = func(context.Context, db.Storage, string) (*vector.Index, error) {
		close(initializing)
		<-releaseInitialization
		return nil, errors.New("test embedding index failure")
	}
	t.Cleanup(func() { openEmbeddingVectorIndex = originalOpen })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- runDaemonWithListen(ctx, "", false, false)
	}()
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(releaseInitialization) })
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop during test cleanup")
		}
	})

	select {
	case <-initializing:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not begin embedding initialization")
	}
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	_, err = os.Stat(runtimePath)
	require.ErrorIs(t, err, os.ErrNotExist,
		"daemon advertised readiness while embedding initialization was blocked")

	if runtime.GOOS != "windows" {
		// A second start must lose at the socket while the first daemon
		// owns the store but hasn't published its runtime record yet.
		startCtx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		err := runDaemonProcess(startCtx, "", false, false, false, nil, io.Discard)
		require.ErrorContains(t, err, "already listening")
	}

	releaseOnce.Do(func() { close(releaseInitialization) })
	select {
	case runErr := <-done:
		require.ErrorContains(t, runErr, "test embedding index failure")
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not return after embedding initialization failed")
	}
	_, err = os.Stat(runtimePath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonLocalBrowserOnSharedNetwork(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "example-token")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
	occupied, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })
	t.Setenv("KATA_WEB_LISTEN", occupied.Addr().String())
	_, record := readRuntimeRecordFromStartedDaemon(t, "0.0.0.0:0")
	local := record.Metadata["web_origin"]
	require.True(t, strings.HasPrefix(local, "http://127.0.0.1:"), local)
	require.Contains(t, strings.Split(record.Metadata["web_capabilities"], ","), "loopback")

	shared := "http://" + record.Address
	_, port, err := net.SplitHostPort(record.Address)
	require.NoError(t, err)
	do := func(origin, method, path string, headers http.Header, want int) *http.Response {
		t.Helper()
		target := origin
		if origin == shared {
			// Connect to the wildcard listener over loopback while preserving its Host.
			target = "http://127.0.0.1:" + port
		}
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("{}")
		}
		req, err := http.NewRequestWithContext(t.Context(), method, target+"/api/v1/ui/"+path, body)
		require.NoError(t, err)
		req.Host = strings.TrimPrefix(origin, "http://")
		req.Header = headers.Clone()
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		require.Equal(t, want, resp.StatusCode, "%s %s", origin, path)
		return resp
	}

	const snapshot = "snapshot?view=all-open"
	for origin, auth := range map[string]string{local: "loopback", shared: "login"} {
		resp := do(origin, http.MethodGet, snapshot, http.Header{"Origin": {origin}}, http.StatusUnauthorized)
		assert.Equal(t, origin, resp.Header.Get(daemonruntime.WebOriginHeader))
		assert.Equal(t, auth, resp.Header.Get(daemonruntime.WebAuthenticationHeader))
	}
	do(shared, http.MethodPost, "session/local", http.Header{"Origin": {shared}}, http.StatusNotFound)
	login := do(local, http.MethodPost, "session/local", http.Header{"Origin": {local}}, http.StatusOK)
	var session api.UISessionResponse
	require.NoError(t, json.NewDecoder(login.Body).Decode(&session))
	require.NotEmpty(t, login.Cookies())
	headers := http.Header{httpd.WebSessionHeader: {session.Session}}
	cookie := login.Cookies()[0]
	headers.Set("Cookie", cookie.Name+"="+cookie.Value)
	do(shared, http.MethodGet, snapshot, headers, http.StatusUnauthorized)
	for origin, auth := range map[string]http.Header{local: headers, shared: {"Authorization": {"Bearer example-token"}}} {
		resp := do(origin, http.MethodGet, snapshot, auth, http.StatusOK)
		var policy httpd.UIPolicy
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&policy))
		assert.Equal(t, origin, policy.Origin)
		assert.True(t, policy.OriginStable)
	}
}

// A declared local hostname signs the browser in without a token, but only for
// direct loopback requests that carry its exact Host and Origin.
func TestDaemonLocalHostnameSignsInWithoutToken(t *testing.T) {
	for _, listen := range []string{"", "127.0.0.1:0"} {
		t.Run(cmp.Or(listen, "browser listener"), func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			t.Setenv("PORT", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			if listen == "" {
				if runtime.GOOS == "windows" {
					t.Skip("Windows uses the shared TCP listener")
				}
				// t.TempDir is too long for a Unix socket path.
				runtimeDir, err := os.MkdirTemp("", "kata")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
				t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
			}
			free, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			address := free.Addr().String()
			require.NoError(t, free.Close())
			if listen != "" {
				listen = address
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[web]\nlisten = \""+address+"\"\npublic_origin = \"http://kata.example\"\nlocal_hostnames = [\"kata.example\"]\n",
			), 0o600))
			_, record := startDaemonAndReadRuntimeRecord(t, listen, false)
			assert.Equal(t, "http://kata.example", record.Metadata["web_origin"])
			require.Contains(t, strings.Split(record.Metadata["web_capabilities"], ","), "loopback")

			do := func(method, path, host string, headers http.Header, want int) *http.Response {
				t.Helper()
				var body io.Reader
				if method == http.MethodPost {
					body = strings.NewReader("{}")
				}
				req, err := http.NewRequestWithContext(t.Context(), method, "http://"+address+path, body)
				require.NoError(t, err)
				req.Host = host
				req.Header = headers.Clone()
				if body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, want, resp.StatusCode, "%s %s", host, path)
				return resp
			}

			const (
				mint     = "/api/v1/ui/session/local"
				snapshot = "/api/v1/ui/snapshot?view=all-open"
			)
			origin := http.Header{"Origin": {"http://kata.example"}}
			challenge := do(http.MethodGet, snapshot, "kata.example", origin, http.StatusUnauthorized)
			assert.Equal(t, "loopback", challenge.Header.Get(daemonruntime.WebAuthenticationHeader))
			do(http.MethodPost, mint, "rebind.example", http.Header{"Origin": {"http://rebind.example"}}, http.StatusBadRequest)
			do(http.MethodPost, mint, "kata.example", http.Header{"Origin": {"http://rebind.example"}}, http.StatusForbidden)
			do(http.MethodPost, mint, "kata.example",
				http.Header{"Origin": {"http://kata.example"}, "X-Forwarded-For": {"192.0.2.10"}}, http.StatusNotFound)

			login := do(http.MethodPost, mint, "kata.example", origin, http.StatusOK)
			var session api.UISessionResponse
			require.NoError(t, json.NewDecoder(login.Body).Decode(&session))
			require.NotEmpty(t, login.Cookies())
			cookie := login.Cookies()[0]
			do(http.MethodGet, snapshot, "kata.example", http.Header{
				httpd.WebSessionHeader: {session.Session}, "Cookie": {cookie.Name + "=" + cookie.Value},
			}, http.StatusOK)
			_, err = os.Stat(filepath.Join(home, "auth-token"))
			require.ErrorIs(t, err, os.ErrNotExist, "a local hostname needs no daemon token")
		})
	}
}

func TestDaemonInsecureReadonlyKeepsSharedBrowserAddress(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	_, record := readDaemonRuntimeRecord(t, "0.0.0.0:0", true)
	require.Equal(t, "http://"+record.Address, record.Metadata["web_origin"])
	require.Contains(t, strings.Split(record.Metadata["web_capabilities"], ","), "readonly")
}

type daemonRuntimeRecordJSON struct {
	Metadata map[string]string `json:"metadata"`
	Network  string            `json:"network"`
	Address  string            `json:"address"`
}

func readRuntimeRecordFromStartedDaemon(t *testing.T, listen string) (*daemonruntime.Namespace, daemonRuntimeRecordJSON) {
	t.Helper()
	return readDaemonRuntimeRecord(t, listen, false)
}

func readDaemonRuntimeRecord(t *testing.T, listen string, insecureReadonly bool) (*daemonruntime.Namespace, daemonRuntimeRecordJSON) {
	t.Helper()
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	return startDaemonAndReadRuntimeRecord(t, listen, insecureReadonly)
}

func startDaemonAndReadRuntimeRecord(t *testing.T, listen string, insecureReadonly bool) (*daemonruntime.Namespace, daemonRuntimeRecordJSON) {
	t.Helper()
	startTestDaemonWithMode(t, listen, insecureReadonly)

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	return ns, waitForRuntimeRecord(t, runtimePath, nil)
}

// waitForRuntimeRecord returns the record at path once a daemon has published
// one that ready accepts. A nil ready accepts every record.
func waitForRuntimeRecord(t *testing.T, path string, ready func(daemonRuntimeRecordJSON) bool) daemonRuntimeRecordJSON {
	t.Helper()
	var record daemonRuntimeRecordJSON
	//nolint:kennlint // sleeptest: the daemon announces that it is ready only through this file.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		// Read the way kata's runtime-record readers do. On Windows os.ReadFile
		// does not share delete access, so it fails while the atomic rename that
		// published the record still holds its handle.
		file, err := safefileio.OpenCurrentUserFile(path)
		if !assert.NoError(collect, err) {
			return
		}
		defer func() { _ = file.Close() }()
		body, err := io.ReadAll(file)
		if !assert.NoError(collect, err) {
			return
		}
		record = daemonRuntimeRecordJSON{}
		assert.NoError(collect, json.Unmarshal(body, &record))
		assert.True(collect, ready == nil || ready(record), "unexpected runtime record: %+v", record)
	}, 10*time.Second, 10*time.Millisecond, "daemon did not publish its runtime record")
	return record
}

// Apps built before links were followed look for the daemon under the hash of
// the database path as typed.
func TestDaemonStart_LinkedHomePublishesRecordUnderTypedPathHash(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	home := filepath.Join(t.TempDir(), "kata")
	if err := os.Symlink(t.TempDir(), home); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	sum := sha256.Sum256([]byte(filepath.Join(home, "kata.db")))
	typedDir := filepath.Join(home, "runtime", hex.EncodeToString(sum[:])[:12])
	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NotEqual(t, typedDir, namespace.DataDir)
	mainStore := kitdaemon.RuntimeStore{Dir: namespace.DataDir}
	mainPath, err := mainStore.Path(os.Getpid())
	require.NoError(t, err)
	typedPath, err := (kitdaemon.RuntimeStore{Dir: typedDir}).Path(os.Getpid())
	require.NoError(t, err)

	t.Run("running", func(t *testing.T) {
		startTestDaemonWithListen(t, "127.0.0.1:0")
		require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: the daemon signals readiness through the runtime record
			_, err := os.Stat(mainPath)
			return err == nil
		}, 3*time.Second, 10*time.Millisecond)

		typed, err := (kitdaemon.RuntimeStore{Dir: typedDir}).List()
		require.NoError(t, err)
		require.Len(t, typed, 1)
		main, err := mainStore.List()
		require.NoError(t, err)
		require.Len(t, main, 1)
		assert.Equal(t, os.Getpid(), typed[0].PID)
		assert.Equal(t, main[0].Address, typed[0].Address)
		assert.NotEmpty(t, main[0].Metadata["web_origin"])
		assert.NotContains(t, typed[0].Metadata, "web_origin")
		assert.Equal(t, "1", typed[0].Metadata[daemonruntime.RuntimeTypedPathKey])
		assert.NotContains(t, main[0].Metadata, daemonruntime.RuntimeTypedPathKey)
	})

	assert.NoFileExists(t, mainPath)
	assert.NoFileExists(t, typedPath)
}

// A marked copy under this database's folder was written by a daemon of another
// database, one a link used to lead to.
func TestDaemonControlsIgnoreTypedPathCopyOfAnotherDatabase(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	child := startSleepProcess(t)
	writeRuntimePID(t, home, child.Process.Pid)
	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	store := kitdaemon.RuntimeStore{Dir: namespace.DataDir}
	records, err := store.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	records[0].Metadata = map[string]string{daemonruntime.RuntimeTypedPathKey: "1"}
	_, err = store.Write(records[0])
	require.NoError(t, err)
	originalLaunch := launchDetachedDaemon
	t.Cleanup(func() { launchDetachedDaemon = originalLaunch })
	launchDetachedDaemon = func(context.Context, string, string, bool, bool, bool) (daemonStartOutput, error) {
		return daemonStartOutput{Action: "started"}, nil
	}

	out, err := defaultStartDetachedDaemon(t.Context(), "", false, false, false)
	require.NoError(t, err)
	assert.Equal(t, "started", out.Action)
	stopped := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "stop")
	assert.Equal(t, "OK daemon action=stop stopped=0\n", string(stopped))
	assert.True(t, kitdaemon.ProcessAlive(child.Process.Pid))

	done := startTestDaemonWithListen(t, "127.0.0.1:0")
	mainPath, err := store.Path(os.Getpid())
	require.NoError(t, err)
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: the daemon signals readiness through the runtime record
		select {
		case err := <-done:
			require.NoError(t, err, "foreground start")
		default:
		}
		_, err := os.Stat(mainPath)
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
}

func TestDaemonStart_RejectsAgentOutputBeforeStartup(t *testing.T) {
	for _, args := range [][]string{
		{"--agent", "daemon", "start", "--listen", "8.8.8.8:7777"},
		{"--format", "agent", "daemon", "start", "--listen", "8.8.8.8:7777"},
	} {
		clitest.ResetFlags(t)
		clitest.SetupKataEnv(t)

		stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)

		require.Error(t, err, "args %v", args)
		ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equal(t, cli.KindUsage, ce.Kind)
		assert.Contains(t, ce.Message, "kata daemon start does not support --agent")
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "kata daemon start does not support --agent")
		assert.NotContains(t, stderr, "non-public")
	}
}

func TestDaemonStart_DetachesByDefaultAfterStartup(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	oldStart := startDetachedDaemon
	t.Cleanup(func() { startDetachedDaemon = oldStart })
	var gotListen string
	var gotInsecureReadonly, gotNoAutoToken bool
	startDetachedDaemon = func(_ context.Context, listen string, insecureReadonly, noAutoToken, _ bool) (daemonStartOutput, error) {
		gotListen = listen
		gotInsecureReadonly = insecureReadonly
		gotNoAutoToken = noAutoToken
		return daemonStartOutput{
			Action:  "started",
			PID:     1234,
			Address: "127.0.0.1:7777",
			WebURL:  "http://127.0.0.1:28888",
		}, nil
	}

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"daemon", "start", "--listen", "127.0.0.1:7777", "--insecure-readonly", "--no-auto-token")

	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:7777", gotListen)
	assert.True(t, gotInsecureReadonly)
	assert.True(t, gotNoAutoToken)
	assert.Equal(t, "started pid=1234 address=127.0.0.1:7777\n"+
		"  web UI:  http://127.0.0.1:28888\n", stdout)
	assert.Empty(t, stderr)
}

func TestDaemonStartOutputFromRecordIncludesWebURL(t *testing.T) {
	record := kitdaemon.RuntimeRecord{
		PID: 1234, Network: "unix", Address: "/tmp/example.sock",
		Metadata: map[string]string{
			"db_path":    "/tmp/example.db",
			"web_origin": "http://127.0.0.1:28888",
		},
	}

	out := daemonStartOutputFromRecord("started", record)

	assert.Equal(t, "started", out.Action)
	assert.Equal(t, 1234, out.PID)
	assert.Equal(t, "unix:///tmp/example.sock", out.Address)
	assert.Equal(t, "/tmp/example.db", out.DBPath)
	assert.Equal(t, "http://127.0.0.1:28888", out.WebURL)
}

func writeIdleDaemonHealthServer(t *testing.T, idleShutdown bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/v1/health":
			if idleShutdown {
				_, _ = fmt.Fprintf(writer,
					`{"ok":true,"api_schema_version":%q,"idle_shutdown":{"timeout":"15m0s","state":"armed"}}`,
					httpd.APISchemaVersion)
				return
			}
			_, _ = fmt.Fprintf(writer, `{"ok":true,"api_schema_version":%q}`, httpd.APISchemaVersion)
		case "/api/v1/ping":
			_, _ = writer.Write([]byte(`{"ok":true,"service":"kata"}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func writeRuntimeRecordFor(t *testing.T, home, addr string, pid int) {
	t.Helper()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:       pid,
		Address:   addr,
		Metadata:  map[string]string{"db_path": filepath.Join(home, "kata.db")},
		StartedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
}

func TestDaemonStart_ReplacesIdleAutostartDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	server := writeIdleDaemonHealthServer(t, true)
	writeRuntimeRecordFor(t, home, strings.TrimPrefix(server.URL, "http://"), child.Process.Pid)

	orig := launchDetachedDaemon
	t.Cleanup(func() { launchDetachedDaemon = orig })
	launchDetachedDaemon = func(context.Context, string, string, bool, bool, bool) (daemonStartOutput, error) {
		if kitdaemon.ProcessAlive(child.Process.Pid) {
			return daemonStartOutput{}, errors.New("replacement started before the idle daemon stopped")
		}
		return daemonStartOutput{Action: "started", PID: 4243, Address: "127.0.0.1:7777"}, nil
	}

	out, err := defaultStartDetachedDaemon(t.Context(), "", false, false, false)

	require.NoError(t, err)
	assert.Equal(t, "replaced", out.Action)
	assert.Equal(t, 4243, out.PID)
	assert.Equal(t, child.Process.Pid, out.ReplacedPID)
}

func TestDaemonStart_ReplacesIdleDaemonDiscoveredAfterCutover(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	server := writeIdleDaemonHealthServer(t, true)
	address := strings.TrimPrefix(server.URL, "http://")
	launches := 0
	orig := launchDetachedDaemon
	t.Cleanup(func() { launchDetachedDaemon = orig })
	launchDetachedDaemon = func(context.Context, string, string, bool, bool, bool) (daemonStartOutput, error) {
		launches++
		if launches == 1 {
			writeRuntimeRecordFor(t, home, address, child.Process.Pid)
			return daemonStartOutput{Action: "already_running", PID: child.Process.Pid, Address: address}, nil
		}
		if kitdaemon.ProcessAlive(child.Process.Pid) {
			return daemonStartOutput{}, errors.New("replacement started before the idle daemon stopped")
		}
		return daemonStartOutput{Action: "started", PID: 4243, Address: address}, nil
	}

	out, err := defaultStartDetachedDaemon(t.Context(), address, false, false, false)

	require.NoError(t, err)
	assert.Equal(t, "replaced", out.Action)
	assert.Equal(t, 4243, out.PID)
	assert.Equal(t, child.Process.Pid, out.ReplacedPID)
	assert.Equal(t, 2, launches)
}

func TestDaemonStart_KeepsResidentDaemonWithoutIdleShutdown(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	server := writeIdleDaemonHealthServer(t, false)
	address := strings.TrimPrefix(server.URL, "http://")
	writeRuntimeRecordFor(t, home, address, os.Getpid())

	orig := launchDetachedDaemon
	t.Cleanup(func() { launchDetachedDaemon = orig })
	launchDetachedDaemon = func(context.Context, string, string, bool, bool, bool) (daemonStartOutput, error) {
		return daemonStartOutput{}, errors.New("resident daemon must not be replaced")
	}

	out, err := defaultStartDetachedDaemon(t.Context(), "", false, false, false)

	require.NoError(t, err)
	assert.Equal(t, "already_running", out.Action)
	assert.Equal(t, os.Getpid(), out.PID)
	assert.Equal(t, address, out.Address)
}

func TestDaemonStart_ReportsReplacedDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	oldStart := startDetachedDaemon
	t.Cleanup(func() { startDetachedDaemon = oldStart })
	startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
		return daemonStartOutput{
			Action: "replaced", PID: 1234, ReplacedPID: 1111, Address: "127.0.0.1:7777",
		}, nil
	}

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "start")

	require.NoError(t, err)
	assert.Equal(t, "replaced auto-started daemon pid=1111; started pid=1234 address=127.0.0.1:7777\n", stdout)
	assert.Empty(t, stderr)
}

func TestDaemonStart_ListenConflictWithExistingDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, clitest.WriteRuntimeFor(home, "127.0.0.1:7777"))

	out, err := defaultStartDetachedDaemon(t.Context(), "100.64.0.5:7777", false, false, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon already running")
	assert.Contains(t, err.Error(), "127.0.0.1:7777")
	assert.Contains(t, err.Error(), "100.64.0.5:7777")
	assert.Empty(t, out)
}

func TestDaemonStart_ListenMatchesExistingDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, clitest.WriteRuntimeFor(home, "100.64.0.5:7777"))

	out, err := defaultStartDetachedDaemon(t.Context(), "100.64.0.5:7777", false, false, false)

	require.NoError(t, err)
	assert.Equal(t, "already_running", out.Action)
	assert.Equal(t, os.Getpid(), out.PID)
	assert.Equal(t, "100.64.0.5:7777", out.Address)
}

func TestDaemonStart_ExplicitListenMatchIgnoresMalformedConfig(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, clitest.WriteRuntimeFor(home, "100.64.0.5:7777"))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("listen =\n"), 0o600))

	out, err := defaultStartDetachedDaemon(t.Context(), "100.64.0.5:7777", false, false, false)

	require.NoError(t, err)
	assert.Equal(t, "already_running", out.Action)
	assert.Equal(t, os.Getpid(), out.PID)
	assert.Equal(t, "100.64.0.5:7777", out.Address)
}

func TestDaemonStart_ConfigListenConflictWithExistingDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, clitest.WriteRuntimeFor(home, "127.0.0.1:7777"))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte(`listen = "100.64.0.5:7777"`+"\n"), 0o600))

	out, err := defaultStartDetachedDaemon(t.Context(), "", false, false, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon already running")
	assert.Contains(t, err.Error(), "127.0.0.1:7777")
	assert.Contains(t, err.Error(), "100.64.0.5:7777")
	assert.Empty(t, out)
}

func TestDaemonStart_PortListenConflictWithExistingDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "8080")
	require.NoError(t, clitest.WriteRuntimeFor(home, "127.0.0.1:7777"))

	out, err := defaultStartDetachedDaemon(t.Context(), "", false, false, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon already running")
	assert.Contains(t, err.Error(), "127.0.0.1:7777")
	assert.Contains(t, err.Error(), "0.0.0.0:8080")
	assert.Empty(t, out)
}

func TestDaemonStart_ForegroundKeepsCurrentProcess(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	oldStart := startDetachedDaemon
	oldRun := runDaemonForeground
	t.Cleanup(func() {
		startDetachedDaemon = oldStart
		runDaemonForeground = oldRun
	})
	var detachedCalled bool
	startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
		detachedCalled = true
		return daemonStartOutput{}, nil
	}
	var gotListen string
	var gotInsecureReadonly bool
	runDaemonForeground = func(_ context.Context, listen string, insecureReadonly, _, _ bool) error {
		gotListen = listen
		gotInsecureReadonly = insecureReadonly
		return nil
	}

	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"daemon", "start", "--foreground", "--listen", "127.0.0.1:7777", "--insecure-readonly")

	require.NoError(t, err)
	assert.False(t, detachedCalled)
	assert.Equal(t, "127.0.0.1:7777", gotListen)
	assert.True(t, gotInsecureReadonly)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
}

func TestDaemonStop_AgentReportsStoppedPID(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeRuntimePID(t, tmp, child.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "stop")

	assert.Equal(t, "OK daemon action=stop pid="+strconv.Itoa(child.Process.Pid)+"\n", string(out))
}

func TestDaemonStop_AgentNoDaemonReportsNoop(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "stop")

	assert.Equal(t, "OK daemon action=stop stopped=0\n", string(out))
}

func TestDaemonStop_DoesNotSignalRuntimeRecordWhosePIDWasReused(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeReusedRuntimePID(t, tmp, child.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "stop")

	assert.Equal(t, "OK daemon action=stop stopped=0\n", string(out))
	assert.True(t, kitdaemon.ProcessAlive(child.Process.Pid))
}

func TestDaemonStop_JSONReportsStoppedPIDs(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeRuntimePID(t, tmp, child.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "daemon", "stop")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Action         string `json:"action"`
		Stopped        int    `json:"stopped"`
		PIDs           []int  `json:"pids"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "stop", got.Action)
	assert.Equal(t, 1, got.Stopped)
	assert.Equal(t, []int{child.Process.Pid}, got.PIDs)
}

func TestDaemonStop_JSONReportsNoop(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "daemon", "stop")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Action         string `json:"action"`
		Stopped        int    `json:"stopped"`
		PIDs           []int  `json:"pids"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "stop", got.Action)
	assert.Equal(t, 0, got.Stopped)
	assert.Empty(t, got.PIDs)
}

func TestDaemonStop_AgentReportsMultiplePIDs(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	first := startSleepProcess(t)
	second := startSleepProcess(t)
	writeRuntimePID(t, tmp, first.Process.Pid)
	writeRuntimePID(t, tmp, second.Process.Pid)

	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "stop"))

	assert.Contains(t, out, "OK daemon action=stop stopped=2 pids=")
	assert.Contains(t, out, strconv.Itoa(first.Process.Pid))
	assert.Contains(t, out, strconv.Itoa(second.Process.Pid))
}

func TestDaemonStop_JSONReportsMultiplePIDs(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	first := startSleepProcess(t)
	second := startSleepProcess(t)
	writeRuntimePID(t, tmp, first.Process.Pid)
	writeRuntimePID(t, tmp, second.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "daemon", "stop")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Action         string `json:"action"`
		Stopped        int    `json:"stopped"`
		PIDs           []int  `json:"pids"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "stop", got.Action)
	assert.Equal(t, 2, got.Stopped)
	assert.ElementsMatch(t, []int{first.Process.Pid, second.Process.Pid}, got.PIDs)
}

func TestDaemonRestart_StartsWhenNoDaemonIsRunning(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	orig := startDetachedDaemon
	t.Cleanup(func() { startDetachedDaemon = orig })
	startDetachedDaemon = func(_ context.Context, listen string, insecureReadonly, noAutoToken, _ bool) (daemonStartOutput, error) {
		assert.Equal(t, "100.64.0.5:7777", listen)
		assert.True(t, insecureReadonly)
		assert.True(t, noAutoToken)
		return daemonStartOutput{
			Action:  "started",
			PID:     4242,
			Address: "127.0.0.1:7777",
			WebURL:  "http://127.0.0.1:28888",
		}, nil
	}

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "restart", "--listen", "100.64.0.5:7777", "--insecure-readonly", "--no-auto-token")

	assert.Equal(t, "started pid=4242 address=127.0.0.1:7777 (was not running)\n"+
		"  web UI:  http://127.0.0.1:28888\n", string(out))
}

func TestDaemonRestart_JSONReportsStartedDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	orig := startDetachedDaemon
	t.Cleanup(func() { startDetachedDaemon = orig })
	startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
		return daemonStartOutput{
			Action: "started", PID: 4242, Address: "127.0.0.1:7777",
			WebURL: "http://127.0.0.1:28888",
		}, nil
	}

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "daemon", "restart")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Action         string `json:"action"`
		Stopped        int    `json:"stopped"`
		PIDs           []int  `json:"pids"`
		PID            int    `json:"pid"`
		Address        string `json:"address"`
		WebURL         string `json:"web_url"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "restart", got.Action)
	assert.Zero(t, got.Stopped)
	assert.Empty(t, got.PIDs)
	assert.Equal(t, 4242, got.PID)
	assert.Equal(t, "127.0.0.1:7777", got.Address)
	assert.Equal(t, "http://127.0.0.1:28888", got.WebURL)
}

func TestDaemonRestart_AgentReportsStartedDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)

	orig := startDetachedDaemon
	t.Cleanup(func() { startDetachedDaemon = orig })
	startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
		return daemonStartOutput{
			Action: "started", PID: 4242, Address: "127.0.0.1:7777",
			WebURL: "http://127.0.0.1:28888",
		}, nil
	}

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "restart")

	assert.Equal(t, "OK daemon action=restart pid=4242 stopped=0 "+
		"web_url=http://127.0.0.1:28888\n", string(out))
}

func TestDaemonRestart_ExplainsDaemonWithoutInstalledExecutable(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	// A current daemon that could not resolve its executable at startup.
	var unavailable *daemonRestart
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		ProcessIdentityV2: identity, PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777",
		StartedAt: time.Now(), Metadata: unavailable.metadata(),
	})
	require.NoError(t, err)

	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "restart")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not identify its installed executable at startup")
	assert.Contains(t, err.Error(), "run 'kata daemon stop', then 'kata daemon start'")
	assert.NotContains(t, err.Error(), "older kata release")
}

func TestDaemonRestart_ValidatesStoppedDaemonStartup(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*testing.T, string)
		wantErr string
	}{
		{
			name: "auth config",
			setup: func(t *testing.T, tmp string) {
				require.NoError(t, os.WriteFile(filepath.Join(tmp, "config.toml"),
					[]byte("listen = \"100.64.0.5:7777\"\n"), 0o600))
			},
			wantErr: "pass --insecure-readonly",
		},
		{
			name: "storage DSN",
			setup: func(t *testing.T, _ string) {
				t.Setenv("KATA_DSN", "mysql://db.example/kata")
			},
			wantErr: "unsupported dsn scheme",
		},
		{
			name: "hooks config",
			setup: func(t *testing.T, tmp string) {
				require.NoError(t, os.WriteFile(filepath.Join(tmp, "hooks.toml"),
					[]byte("[[hook]]\nevent =\n"), 0o600))
			},
			wantErr: "parse hooks config",
		},
		{
			name: "embedding config",
			setup: func(t *testing.T, tmp string) {
				require.NoError(t, os.WriteFile(filepath.Join(tmp, "config.toml"), []byte(`
[search.embeddings]
base_url = "http://embedding.example"
model = "example-model"
`), 0o600))
			},
			wantErr: "embedding client",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			tmp := clitest.SetupKataEnv(t)

			tt.setup(t, tmp)

			orig := startDetachedDaemon
			t.Cleanup(func() { startDetachedDaemon = orig })
			startCalled := false
			startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
				startCalled = true
				return daemonStartOutput{}, errors.New("replacement startup attempted")
			}

			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "restart")

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.False(t, startCalled)
		})
	}
}

func TestValidateFederationStartupConfigActors(t *testing.T) {
	tests := []struct {
		name     string
		actor    string
		provider []string
		wantErr  string
	}{
		{name: "valid", actor: "user-a"},
		{name: "provider supplies actor after startup", provider: []string{"access-helper", "credentials"}},
		{name: "empty", actor: "", wantErr: "actor must be non-empty"},
		{name: "reserved", actor: "BOOTSTRAP", wantErr: `actor "bootstrap" is reserved`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.DaemonConfig{
				Federation: config.FederationConfig{
					Projects: []config.FederationProjectConfig{{Actor: tt.actor, CredentialProvider: tt.provider}},
				},
			}

			err := validateFederationStartupConfig(cfg)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "federation.project[0].actor")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDaemonFederationConfigUnavailableHubDoesNotDelayReadiness(t *testing.T) {
	requestStarted := make(chan struct{})
	var requestOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestOnce.Do(func() { close(requestStarted) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	baseURL := startDaemonWithFederationConfig(t, federationDaemonConfig(
		hub.URL, `token = "catalog-bearer"`,
	))
	select {
	case <-requestStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("federation config reconciliation did not begin")
	}

	client := &http.Client{Timeout: time.Second}
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/ping", nil)
	require.NoError(t, reqErr)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var ping struct {
		OK bool `json:"ok"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ping))
	assert.True(t, ping.OK)

	health := readDaemonFederationHealth(t, baseURL)
	releaseOnce.Do(func() { close(release) })
	assert.True(t, health.OK)
	require.NotNil(t, health.FederationConfig)
	assert.Equal(t, 1, health.FederationConfig.Configured)
	assert.Equal(t, 1, health.FederationConfig.Pending)
	require.NotNil(t, health.FederationConfig.LastAttemptAt)
}

const daemonFederationHubProjectUID = "01HZNQ7VFPK1XGD8R5MABCD4EZ"

func TestDaemonFederationConfigRetriesWhenHubAppearsAndConverges(t *testing.T) {
	var catalogRequests atomic.Int32
	var hubAvailable atomic.Bool
	// Keep the port bound so another test daemon cannot answer the hub requests.
	// HTTP 503 exercises the same unavailable-hub retry as a refused connection.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer catalog-bearer" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !hubAvailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		catalogRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project": map[string]any{
					"id": 42, "uid": daemonFederationHubProjectUID, "name": "hub-project",
				},
			})
		case "/api/v1/projects/42/federation/enable":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id": 42, "project_uid": daemonFederationHubProjectUID,
				"project_name": "hub-project", "replay_horizon_event_id": 9,
				"baseline_through_event_id": 6,
			})
		case "/api/v1/federation/enrollments":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 71, "actor": "identity-user",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(hub.Close)
	baseURL := startDaemonWithFederationConfig(t, federationDaemonConfig(
		hub.URL, `token = "catalog-bearer"`,
	))

	waitForDaemonFederationHealth(t, baseURL, func(health daemonFederationHealth) bool {
		return health.FederationConfig != nil &&
			health.FederationConfig.LastErrorCategory == "hub_unavailable"
	})

	hubAvailable.Store(true)

	waitForDaemonFederationHealth(t, baseURL, func(health daemonFederationHealth) bool {
		return health.OK &&
			health.FederationConfig != nil &&
			health.FederationConfig.Reconciled == 1 &&
			health.FederationConfig.Pending == 0 &&
			health.FederationConfig.Conflicted == 0
	})
	assert.Positive(t, catalogRequests.Load())
}

func TestDaemonFederationConfigEmptyTokenEnvFailsOpenWithoutGlobalBearer(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "daemon-global-bearer")
	t.Setenv("KATA_TEST_EMPTY_HUB_TOKEN", "")
	var requests atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(hub.Close)

	baseURL := startDaemonWithFederationConfig(t, federationDaemonConfig(
		hub.URL, `token_env = "KATA_TEST_EMPTY_HUB_TOKEN"`,
	))
	waitForDaemonFederationHealth(t, baseURL, func(health daemonFederationHealth) bool {
		return health.OK &&
			health.FederationConfig != nil &&
			health.FederationConfig.Pending == 1 &&
			health.FederationConfig.LastErrorCategory == "hub_authentication"
	})
	assert.Zero(t, requests.Load(), "empty catalog token_env must fail before sending any bearer")
}

func TestDaemonFederationConfigNoMappingsSkipsReconcilerFactory(t *testing.T) {
	var factoryCalls atomic.Int32
	original := newFederationConfigReconciler
	newFederationConfigReconciler = func(
		cfg federation.ReconcilerConfig,
	) federationConfigReconciler {
		factoryCalls.Add(1)
		return original(cfg)
	}
	t.Cleanup(func() { newFederationConfigReconciler = original })

	baseURL := startDaemonWithFederationConfig(t, "")
	client := &http.Client{Timeout: time.Second}
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/ping", nil)
	require.NoError(t, reqErr)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Zero(t, factoryCalls.Load())
}

func TestDaemonWiresNamedCatalogToFederationRebindRoute(t *testing.T) {
	baseURL := startDaemonWithFederationConfig(t, `
[[daemon]]
name = "primary-hub"
url = "https://hub.example"
`)
	// Project authorization rejects unknown IDs before catalog resolution.
	// Use a real local project so this test reaches the configured catalog.
	createRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		baseURL+"/api/v1/projects", strings.NewReader(`{"name":"spoke-project","actor":"operator"}`))
	require.NoError(t, err)
	createRequest.Header.Set("Content-Type", "application/json")
	created, err := http.DefaultClient.Do(createRequest)
	require.NoError(t, err)
	defer func() { _ = created.Body.Close() }()
	require.Equal(t, http.StatusOK, created.StatusCode)
	var project struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.NewDecoder(created.Body).Decode(&project))
	require.Positive(t, project.Project.ID)
	requestBody := strings.NewReader(`{"hub_catalog":"primary-hub"}`)
	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost,
		fmt.Sprintf("%s/api/v1/federation/replicas/%d/actions/rebind", baseURL, project.Project.ID), requestBody,
	)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusConflict, response.StatusCode, string(body))
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &envelope))
	assert.Equal(t, "federation_binding_conflict", envelope.Error.Code, string(body))
}

type daemonFederationHealth struct {
	OK               bool                        `json:"ok"`
	FederationConfig *api.FederationConfigHealth `json:"federation_config"`
}

func startDaemonWithFederationConfig(t *testing.T, configBody string) string {
	t.Helper()
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"), []byte(configBody), 0o600,
	))

	return launchDaemon(t)
}

func launchDaemon(t *testing.T) string {
	t.Helper()
	return launchDaemonWithTimeout(t, 10*time.Second)
}

func launchDaemonWithTimeout(t *testing.T, startupTimeout time.Duration) string {
	t.Helper()
	url, _ := launchDaemonUntilExit(t, startupTimeout)
	return url
}

func TestAutostartDaemonExitsAfterRemoval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows locks open database files")
	}
	originalInterval := autostartPathInterval
	autostartPathInterval = 10 * time.Millisecond
	t.Cleanup(func() { autostartPathInterval = originalInterval })
	t.Run("non-directory parent", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "parent")
		require.NoError(t, os.WriteFile(parent, nil, 0o600))
		path := filepath.Join(parent, "kata.db")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var removed string
		watchAutostartPaths(ctx, autostartPathCheck([]string{path}), func(p string) { removed = p })
		require.Equal(t, path, removed)
	})
	t.Run("ignore symlink loop", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "loop")
		require.NoError(t, os.Symlink(path, path))
		missing := filepath.Join(filepath.Dir(path), "missing")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var removed string
		watchAutostartPaths(ctx, autostartPathCheck([]string{path, missing}), func(p string) { removed = p })
		require.Equal(t, missing, removed)
	})
	for _, target := range []string{"home", "database", "replacement", "explicit start"} {
		t.Run(target, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			path := filepath.Join(t.TempDir(), "kata.db")
			t.Setenv("KATA_DB", path)
			t.Setenv("PORT", "")
			marker := "1"
			if target == "explicit start" {
				marker = ""
			}
			t.Setenv(daemonruntime.AutoStartMarkerEnv, marker)
			t.Setenv("KATA_AUTOSTART_IDLE_TIMEOUT", "")
			_, done := launchDaemonUntilExit(t, 10*time.Second)
			switch target {
			case "home":
				require.NoError(t, os.RemoveAll(home))
			case "replacement":
				require.NoError(t, os.WriteFile(path+".new", nil, 0o600))
				require.NoError(t, os.Rename(path+".new", path))
			case "explicit start":
				require.NoError(t, os.Remove(path))
				select {
				case err := <-done:
					t.Fatalf("explicitly started daemon exited after database removal: %v", err)
				case <-time.After(250 * time.Millisecond): //nolint:kennlint // deadlinetest: an explicit daemon must stay running across multiple path checks
					return
				}
			default:
				require.NoError(t, os.Remove(path))
			}
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("daemon still running after path change")
			}
		})
	}
}

func launchDaemonUntilExit(t *testing.T, startupTimeout time.Duration) (string, <-chan error) {
	t.Helper()
	done := startTestDaemonWithListen(t, "127.0.0.1:0")
	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	var record daemonRuntimeRecordJSON
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: the daemon publishes its listen address through the runtime record
		body, readErr := os.ReadFile(runtimePath) //nolint:gosec // test-owned KATA_HOME
		return readErr == nil && json.Unmarshal(body, &record) == nil
	}, startupTimeout, 10*time.Millisecond)
	return "http://" + record.Address, done
}

func startTestDaemonWithListen(t *testing.T, listen string) <-chan error {
	t.Helper()
	return startTestDaemonWithMode(t, listen, false)
}

func startTestDaemonWithMode(t *testing.T, listen string, insecureReadonly bool) <-chan error {
	t.Helper()
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client {
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- runDaemonWithListen(ctx, listen, insecureReadonly, false)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})
	return done
}

func waitForDaemonFederationHealth(t *testing.T, baseURL string, ready func(daemonFederationHealth) bool) {
	t.Helper()
	//nolint:kennlint // sleeptest: the daemon reports reconciliation only through its health endpoint.
	require.Eventually(t, func() bool {
		return ready(readDaemonFederationHealth(t, baseURL))
	}, 5*time.Second, 20*time.Millisecond)
}

func readDaemonFederationHealth(t *testing.T, baseURL string) daemonFederationHealth {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/health", nil)
	require.NoError(t, reqErr)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var health daemonFederationHealth
	require.NoError(t, json.Unmarshal(body, &health), string(body))
	return health
}

func federationDaemonConfig(hubURL, authLine string) string {
	return fmt.Sprintf(`
[[daemon]]
name = "primary"
url = %q
%s
allow_insecure = true

[[federation.project]]
hub = "primary"
spoke_project = "spoke-project"
hub_project = "hub-project"
actor = "user-a"
`, hubURL, authLine)
}

func TestDaemonReload_AgentReportsReloadedPID(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeRuntimePID(t, tmp, child.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "daemon", "reload")

	assert.Equal(t, "OK daemon action=reload pid="+strconv.Itoa(child.Process.Pid)+"\n", string(out))
}

func TestDaemonReload_JSONReportsReloadedPID(t *testing.T) {
	clitest.ResetFlags(t)
	tmp := clitest.SetupKataEnv(t)
	child := startSleepProcess(t)
	writeRuntimePID(t, tmp, child.Process.Pid)

	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "daemon", "reload")

	var got struct {
		KataAPIVersion int    `json:"kata_api_version"`
		Action         string `json:"action"`
		PID            int    `json:"pid"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.Equal(t, "reload", got.Action)
	assert.Equal(t, child.Process.Pid, got.PID)
}

func TestHealth_AgentReportsOK(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))

	out := clitest.ExecuteRoot(t, cmd, "--agent", "health")
	assert.Equal(t, "OK health ok=true daemon=running\n", string(out))
}

func TestDaemonStart_ListenFlagRejectsPublicAddress(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))

	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"daemon", "start", "--foreground", "--listen", "8.8.8.8:7777"})

	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-public")
}

func TestDaemonStart_ListenFlagRejectsMalformed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))

	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"daemon", "start", "--foreground", "--listen", "not-a-host-port"})

	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--listen")
}

func TestListenFromPortEnv(t *testing.T) {
	t.Run("PORT yields wildcard bind", func(t *testing.T) {
		t.Setenv(daemonruntime.AutoStartMarkerEnv, "")
		t.Setenv("PORT", "8080")
		addr, ok := listenFromPortEnv()
		require.True(t, ok)
		assert.Equal(t, "0.0.0.0:8080", addr)
	})
	t.Run("auto-start marker suppresses PORT reading", func(t *testing.T) {
		// The implicit auto-start child inherits the parent environment,
		// so a stray PORT on a developer's shell must not flip it onto
		// wildcard TCP — the spawner stamps the marker for that reason.
		t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
		t.Setenv("PORT", "8080")
		_, ok := listenFromPortEnv()
		assert.False(t, ok)
	})
	t.Run("invalid PORT is ignored", func(t *testing.T) {
		t.Setenv(daemonruntime.AutoStartMarkerEnv, "")
		t.Setenv("PORT", "not-a-port")
		_, ok := listenFromPortEnv()
		assert.False(t, ok)
	})
}

func TestAutostartIdleControllerRequiresMarkerAndOwnerLocalExposure(t *testing.T) {
	localDaemon := kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/kata.sock"}
	localWeb := httpd.WebEndpoint{
		Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:27123"},
		Origin:   "http://127.0.0.1:27123",
	}
	configured := config.DaemonConfig{AutostartIdleTimeout: "15m"}

	controller, ineligible, err := newAutostartIdleController(
		configured, false, localDaemon, localWeb, func(time.Duration) {},
	)
	require.NoError(t, err)
	require.Nil(t, controller)
	require.False(t, ineligible)

	controller, ineligible, err = newAutostartIdleController(
		configured, true,
		kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "100.64.0.5:7777"},
		localWeb, func(time.Duration) {},
	)
	require.NoError(t, err)
	require.Nil(t, controller)
	require.True(t, ineligible)

	controller, ineligible, err = newAutostartIdleController(
		configured, true, localDaemon, localWeb, func(time.Duration) {},
	)
	require.NoError(t, err)
	require.NotNil(t, controller)
	require.False(t, ineligible)
	require.Equal(t, 15*time.Minute, controller.Snapshot().Timeout)
}

func TestAnnounceIdleShutdownNamesTheTimeout(t *testing.T) {
	var out bytes.Buffer

	announceIdleShutdown(&out, 15*time.Minute)

	assert.Equal(t, "kata daemon: idle shutdown after 15m0s without client activity\n", out.String())
}

func TestWithoutEnvironmentKeyRemovesOnlyAutostartMarker(t *testing.T) {
	got := withoutEnvironmentKey([]string{
		"PATH=/example/bin",
		daemonruntime.AutoStartMarkerEnv + "=1",
		"kata_autostart=1",
		"Kata_Autostart=1",
		"KATA_AUTOSTART_IDLE_TIMEOUT=15m",
	}, daemonruntime.AutoStartMarkerEnv)

	assert.Equal(t, []string{
		"PATH=/example/bin",
		"KATA_AUTOSTART_IDLE_TIMEOUT=15m",
	}, got)
}

// TestDaemonStart_PortEnvBindsWildcard verifies that when the platform
// injects PORT and the daemon is started explicitly in the foreground (no auto-start
// marker), with no --listen flag and no config value, the bind address
// is derived from PORT as 0.0.0.0:$PORT. With no token configured, the
// auth-startup guard refuses the non-loopback bind — and the refusal
// names the derived address, proving the PORT path was taken and the
// address passed validation.
func TestDaemonStart_PortEnvBindsWildcard(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "")
	t.Setenv("PORT", "8081")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")

	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"daemon", "start", "--foreground"})

	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0.0.0.0:8081")
}

// TestDaemonStart_ConfigFileListenIsHonored verifies that
// <KATA_HOME>/config.toml's `listen = ...` value is picked up when the
// --listen flag is absent. We use an obviously-public address so the
// validator rejects it before the daemon actually starts — this lets us
// assert that the config value was consulted (otherwise the daemon would
// fall through to the Unix-socket path and not error).
func TestDaemonStart_ConfigFileListenIsHonored(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "config.toml"),
		[]byte(`listen = "8.8.8.8:7777"`+"\n"), 0o600))

	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"daemon", "start", "--foreground"})

	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-public",
		"config.toml listen value must reach the validator")
}

// TestDaemonStart_FlagWinsOverConfigFile asserts the --listen flag
// takes precedence over <KATA_HOME>/config.toml.
func TestDaemonStart_FlagWinsOverConfigFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	// Config file says one thing, flag says another — flag must win.
	// Both are public so the daemon will reject either, but only the
	// flag's address should appear in the error.
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "config.toml"),
		[]byte(`listen = "1.1.1.1:7777"`+"\n"), 0o600))

	cmd := clitest.NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"daemon", "start", "--foreground", "--listen", "8.8.8.8:7777"})

	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "8.8.8.8")
	assert.NotContains(t, err.Error(), "1.1.1.1",
		"config.toml value must NOT win when --listen is set")
}

func TestNewDaemonTelemetryReporterUsesInstanceUID(t *testing.T) {
	tmp := t.TempDir()
	store := realdaemon.OpenKataTestDB(t, filepath.Join(tmp, "kata.db"))
	defer func() { _ = store.Close() }()

	var got telemetry.Options
	orig := newTelemetryReporter
	newTelemetryReporter = func(opts telemetry.Options) telemetry.Client {
		got = opts
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = orig })

	reporter := newDaemonTelemetryReporter(t.Context(), store)

	require.NotNil(t, reporter)
	assert.Equal(t, store.InstanceUID(), got.DistinctID)
	assert.NotEmpty(t, got.Version)
	assert.NotEmpty(t, got.Commit)
	createdAt, err := store.InstanceCreatedAt(t.Context())
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), got.InstalledAt, time.Minute, "a fresh install passes its creation time")
	assert.True(t, createdAt.Equal(got.InstalledAt))
}

func TestNewDaemonTelemetryReporterSendsUnstampedInstanceWithoutAge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kata.db")
	store := realdaemon.OpenKataTestDB(t, path)
	_, err := store.ExecContext(t.Context(), `DELETE FROM meta WHERE key=?`, db.MetaKeyInstanceCreatedAt)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	store = realdaemon.OpenKataTestDB(t, path)
	defer func() { _ = store.Close() }()

	var got telemetry.Options
	orig := newTelemetryReporter
	newTelemetryReporter = func(opts telemetry.Options) telemetry.Client {
		got = opts
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = orig })

	newDaemonTelemetryReporter(t.Context(), store)

	assert.Equal(t, store.InstanceUID(), got.DistinctID)
	assert.True(t, got.InstalledAt.IsZero(), "unstamped install passed %v", got.InstalledAt)
}

func TestNewDaemonTelemetryReporterSendsWithoutAgeWhenCreationTimeUnreadable(t *testing.T) {
	store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
	defer func() { _ = store.Close() }()
	_, err := store.ExecContext(t.Context(), `UPDATE meta SET value='not-a-time' WHERE key=?`, db.MetaKeyInstanceCreatedAt)
	require.NoError(t, err)

	called := false
	var got telemetry.Options
	orig := newTelemetryReporter
	newTelemetryReporter = func(opts telemetry.Options) telemetry.Client {
		called = true
		got = opts
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = orig })

	newDaemonTelemetryReporter(t.Context(), store)

	require.True(t, called, "an unreadable creation time still builds a reporter")
	assert.Equal(t, store.InstanceUID(), got.DistinctID)
	assert.True(t, got.InstalledAt.IsZero(), "unreadable creation time passed %v", got.InstalledAt)
}

func TestDaemonTelemetryProducersIncludeProjectCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
		defer func() { _ = store.Close() }()
		for i := range 37 {
			_, err := store.CreateProject(t.Context(), fmt.Sprintf("example-project-%d", i))
			require.NoError(t, err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()
		reporter := &clitest.FakeTelemetryReporter{}
		captureDaemonStartedTelemetry(ctx, store, reporter)
		startDaemonTelemetryHeartbeat(ctx, workers, store, reporter)

		synctest.Wait()
		require.Equal(t, 2, reporter.EventCount())
		for i, name := range []string{"daemon_started", "daemon_active"} {
			event := reporter.EventAt(i)
			assert.Equal(t, name, event.Event)
			assert.Equal(t, "21-100", event.Properties["project_count"])
		}
	})
}

func TestRunDaemonTelemetryHeartbeatEmitsDailyActiveEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var capturesMu sync.Mutex
		captures := []time.Time{}
		capturesSnapshot := func() []time.Time {
			capturesMu.Lock()
			defer capturesMu.Unlock()
			return append([]time.Time(nil), captures...)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runDaemonTelemetryHeartbeat(ctx, func(context.Context) {
				capturesMu.Lock()
				captures = append(captures, time.Now())
				capturesMu.Unlock()
			})
		}()

		synctest.Wait()
		got := capturesSnapshot()
		require.Len(t, got, 1)
		first := got[0]

		time.Sleep(daemonTelemetryHeartbeatInterval - time.Nanosecond)
		synctest.Wait()
		require.Len(t, capturesSnapshot(), 1)

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		got = capturesSnapshot()
		require.Len(t, got, 2)
		assert.Equal(t, first.Add(daemonTelemetryHeartbeatInterval), got[1])

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("heartbeat goroutine did not exit after cancellation")
		}
	})
}

func TestVectorsPathForDSN(t *testing.T) {
	// Derived from the database filename so two SQLite databases in one
	// directory never share sidecar state.
	got, err := vectorsPathForDSN("/var/lib/kata/kata.db")
	if err != nil || got != "/var/lib/kata/kata.vectors.db" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = vectorsPathForDSN("sqlite:///var/lib/kata/kata.db")
	if err != nil || got != "/var/lib/kata/kata.vectors.db" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = vectorsPathForDSN("/var/lib/kata/other.db")
	if err != nil || got != "/var/lib/kata/other.vectors.db" {
		t.Fatalf("got %q, %v", got, err)
	}
	// A path without a .db suffix gets .vectors appended, so it can never
	// collide with the .db-suffixed form of the same stem: data and data.db
	// in one directory must map to distinct sidecars.
	got, err = vectorsPathForDSN("/var/lib/kata/data")
	if err != nil || got != "/var/lib/kata/data.vectors" {
		t.Fatalf("got %q, %v", got, err)
	}
	withDB, err := vectorsPathForDSN("/var/lib/kata/data.db")
	if err != nil || withDB == got {
		t.Fatalf("data and data.db must not share a sidecar: %q vs %q (%v)", got, withDB, err)
	}
	got, err = vectorsPathForDSN("postgres://h/db")
	if err != nil || got != "" {
		t.Fatalf("postgres uses canonical pgvector tables, got %q, %v", got, err)
	}
}

func TestPreflightEmbeddingStartupLetsKitRejectInvalidTokenBudget(t *testing.T) {
	_, _, err := PreflightEmbeddingStartup(config.EmbeddingsConfig{
		BaseURL:            "http://127.0.0.1:11434/v1",
		Model:              "example-model",
		ModelContextTokens: 32_000,
		MaxBatchTokens:     31_999,
	}, filepath.Join(t.TempDir(), "kata.db"))
	require.Error(t, err)
	assert.ErrorContains(t, err, "embedding batching")
}

func TestGitHubSyncRunnerInterval(t *testing.T) {
	t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "")
	assert.Equal(t, 5*time.Minute, githubSyncRunnerInterval())

	t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "25")
	assert.Equal(t, 25*time.Millisecond, githubSyncRunnerInterval())

	t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "0")
	assert.Equal(t, 5*time.Minute, githubSyncRunnerInterval())

	t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "not-a-number")
	assert.Equal(t, 5*time.Minute, githubSyncRunnerInterval())
}

func TestDaemonGitHubSyncHTTPFetcherUsesCredentialConfig(t *testing.T) {
	var captured githubsync.HTTPFetcherConfig
	orig := newGitHubSyncHTTPFetcher
	newGitHubSyncHTTPFetcher = func(cfg githubsync.HTTPFetcherConfig) *githubsync.HTTPFetcher {
		captured = cfg
		return orig(cfg)
	}
	t.Cleanup(func() { newGitHubSyncHTTPFetcher = orig })

	tokenEnv := "EXAMPLE_" + "GITHUB_TOKEN"
	cfg := config.GitHubSyncConfig{
		TokenEnv: tokenEnv,
		Apps: []config.GitHubAppConfig{{
			Host:           "github.com",
			Owner:          "example-owner",
			AppID:          123,
			InstallationID: 456,
			PrivateKeyPath: "/secure/example.pem",
		}},
	}
	fetcher := newConfiguredGitHubSyncFetcher(cfg)
	require.IsType(t, &githubsync.HTTPFetcher{}, fetcher)

	resolver, ok := captured.CredentialResolver.(*githubsync.CredentialResolver)
	require.True(t, ok)
	appKind, err := resolver.ResolveKind(t.Context(), githubsync.Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	})
	require.NoError(t, err)
	assert.Equal(t, githubsync.CredentialKindApp, appKind)

	t.Setenv(tokenEnv, "env-token")
	envKind, err := resolver.ResolveKind(t.Context(), githubsync.Binding{
		Host:  "github.com",
		Owner: "other-owner",
		Repo:  "example-repo",
	})
	require.NoError(t, err)
	assert.Equal(t, githubsync.CredentialKindEnv, envKind)
}

func TestDaemonStartGitHubSyncHTTPFetcherUsesConfigFileCredentials(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[github_sync]
token_env = "EXAMPLE_GITHUB_TOKEN"

[[github_sync.app]]
host = "github.com"
owner = "example-owner"
app_id = 123
installation_id = 456
private_key_path = "/secure/example.pem"
`), 0o600))

	origTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client {
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = origTelemetry })

	captured := make(chan githubsync.HTTPFetcherConfig, 1)
	origFetcher := newGitHubSyncHTTPFetcher
	newGitHubSyncHTTPFetcher = func(cfg githubsync.HTTPFetcherConfig) *githubsync.HTTPFetcher {
		select {
		case captured <- cfg:
		default:
		}
		return origFetcher(cfg)
	}
	t.Cleanup(func() { newGitHubSyncHTTPFetcher = origFetcher })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})

	var cfg githubsync.HTTPFetcherConfig
	select {
	case cfg = <-captured:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not construct GitHub sync HTTP fetcher")
	}
	resolver, ok := cfg.CredentialResolver.(*githubsync.CredentialResolver)
	require.True(t, ok)
	kind, err := resolver.ResolveKind(t.Context(), githubsync.Binding{
		Host:  "github.com",
		Owner: "example-owner",
		Repo:  "example-repo",
	})
	require.NoError(t, err)
	assert.Equal(t, githubsync.CredentialKindApp, kind)

	t.Setenv("EXAMPLE_GITHUB_TOKEN", "env-token")
	envKind, err := resolver.ResolveKind(t.Context(), githubsync.Binding{
		Host:  "github.com",
		Owner: "other-owner",
		Repo:  "example-repo",
	})
	require.NoError(t, err)
	assert.Equal(t, githubsync.CredentialKindEnv, envKind)
}

func TestDaemonStartGitHubSyncRunnerCreatesOneRunnerWithDaemonDBAndFetcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "25")
		store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
		defer func() { _ = store.Close() }()
		fetcher := &daemonGitHubSyncFetcher{}
		bcast := httpd.NewEventBroadcaster()
		runner := &recordingGitHubSyncDaemonRunner{runCalled: make(chan struct{})}
		var configs []githubsync.RunnerConfig
		orig := newGitHubSyncDaemonRunner
		newGitHubSyncDaemonRunner = func(cfg githubsync.RunnerConfig) issueSyncDaemonRunner {
			configs = append(configs, cfg)
			return runner
		}
		t.Cleanup(func() { newGitHubSyncDaemonRunner = orig })

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		wake := startGitHubSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(bcast, hooks.NewNoop()), log.New(io.Discard, "", 0), nil)
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()

		synctest.Wait()
		require.True(t, runner.wasRun())
		require.Len(t, configs, 1)
		assert.Same(t, store, configs[0].Store)
		assert.Same(t, fetcher, configs[0].Fetcher)
		assert.Equal(t, 25*time.Millisecond, configs[0].Interval)
		assert.NotNil(t, configs[0].Wake)
		assert.NotNil(t, configs[0].EventSinkFrom)
		assert.NotNil(t, configs[0].Logger)
		require.NotNil(t, wake)
		require.NotPanics(t, wake)
	})
}

func TestDaemonStartGitHubSyncRunnerNilFetcherUsesHTTPFetcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "25")
		store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
		defer func() { _ = store.Close() }()
		runner := &recordingGitHubSyncDaemonRunner{runCalled: make(chan struct{})}
		var configs []githubsync.RunnerConfig
		orig := newGitHubSyncDaemonRunner
		newGitHubSyncDaemonRunner = func(cfg githubsync.RunnerConfig) issueSyncDaemonRunner {
			configs = append(configs, cfg)
			return runner
		}
		t.Cleanup(func() { newGitHubSyncDaemonRunner = orig })

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		startGitHubSyncRunner(ctx, workers, nil, store, nil, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), hooks.NewNoop()), log.New(io.Discard, "", 0), nil)
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()

		synctest.Wait()
		require.True(t, runner.wasRun())
		require.Len(t, configs, 1)
		require.IsType(t, &githubsync.HTTPFetcher{}, configs[0].Fetcher)
	})
}

func TestDaemonGitHubSyncRunnerTickerSyncsDueBindingWithoutManualOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "10")
		store, project, binding := newDaemonGitHubSyncStore(t)
		fetcher := newDaemonGitHubSyncFetcher(binding)
		fetcher.issues = []githubsync.Issue{daemonGitHubSyncIssue(101, 1, "first issue")}
		bcast := httpd.NewEventBroadcaster()

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		startGitHubSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(bcast, hooks.NewNoop()), log.New(io.Discard, "", 0), nil)
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()

		synctest.Wait()
		got, err := store.IssueSyncBindingByID(ctx, binding.ID)
		require.NoError(t, err)
		require.NotNil(t, got.LastCursorAt)
		status, err := syncfixture.SingleIssueSyncStatus(ctx, store, project.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, status.LastCreated)
		assert.Equal(t, int64(1), fetcher.repositoryCallCount())
	})
}

func TestDaemonGitHubSyncRunnerBroadcastsNativeImportEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "10")
		store, project, binding := newDaemonGitHubSyncStore(t)
		fetcher := newDaemonGitHubSyncFetcher(binding)
		fetcher.issues = []githubsync.Issue{daemonGitHubSyncIssue(101, 1, "first issue")}
		bcast := httpd.NewEventBroadcaster()
		sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
		defer sub.Unsub()
		hookSink := &recordingDaemonHookSink{}

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		startGitHubSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(bcast, hookSink), log.New(io.Discard, "", 0), nil)
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()

		synctest.Wait()
		var msg httpd.StreamMsg
		select {
		case msg = <-sub.Ch:
		default:
			t.Fatal("GitHub sync import event was not published")
		}
		require.Equal(t, httpd.StreamKindEvent, msg.Kind)
		require.NotNil(t, msg.Event)
		assert.Equal(t, project.ID, msg.ProjectID)
		require.Equal(t, []int64{msg.Event.ID}, hookSink.eventIDs())

		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		select {
		case extra := <-sub.Ch:
			t.Fatalf("unexpected duplicate GitHub sync event: %#v", extra)
		default:
		}
	})
}

func TestDaemonGitHubSyncRunnerDoesNotOverlapWakeWhileBindingIsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "10")
		store, _, binding := newDaemonGitHubSyncStore(t)
		fetcher := newDaemonGitHubSyncFetcher(binding)
		fetcher.issues = []githubsync.Issue{daemonGitHubSyncIssue(101, 1, "first issue")}
		fetcher.blockRepository = make(chan struct{})
		fetcher.releaseRepository = make(chan struct{})

		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		wake := startGitHubSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), hooks.NewNoop()), log.New(io.Discard, "", 0), nil)
		defer func() {
			cancel()
			require.True(t, workers.Wait(t.Context()))
		}()

		synctest.Wait()
		select {
		case <-fetcher.blockRepository:
		default:
			t.Fatal("repository fetch did not start")
		}
		synctest.Wait()
		require.Equal(t, int64(1), fetcher.repositoryCallCount())
		for range 5 {
			wake()
		}
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int64(1), fetcher.repositoryCallCount())

		close(fetcher.releaseRepository)
		synctest.Wait()
		got, err := store.IssueSyncBindingByID(ctx, binding.ID)
		require.NoError(t, err)
		require.NotNil(t, got.LastCursorAt)
		assert.Equal(t, int64(1), fetcher.repositoryCallCount())
	})
}

func TestDefaultEndpointForOS(t *testing.T) {
	ns := &daemonruntime.Namespace{SocketDir: t.TempDir()}

	t.Run("windows uses loopback TCP", func(t *testing.T) {
		ep := defaultEndpointForOS(ns, "windows")
		assert.Equal(t, "tcp", ep.Network)
		assert.Equal(t, "127.0.0.1:0", ep.Address)
	})

	t.Run("unix uses runtime socket", func(t *testing.T) {
		ep := defaultEndpointForOS(ns, "linux")
		assert.Equal(t, "unix", ep.Network)
		assert.Equal(t, "unix://"+filepath.Join(ns.SocketDir, "daemon.sock"), ep.ConfigAddress())
	})
}

func TestPreflightDaemonStartupWebConfig(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "config.toml"), []byte(`
[web]
listen = "127.0.0.1:27123"
public_origin = "https://daemon.example"
`), 0o600))

	startup, err := preflightDaemonStartup(t.Context(), "", false, false)
	require.NoError(t, err)
	assert.Equal(t, config.WebConfig{
		Listen:       "127.0.0.1:27123",
		PublicOrigin: "https://daemon.example",
	}, startup.Web)
}

func TestDaemonRuntimeWebMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker string
	}{
		{name: "automatic", marker: "1"},
		{name: "manual", marker: ""},
		{name: "other value", marker: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			clitest.SetupKataEnv(t)
			t.Setenv("PORT", "")
			t.Setenv(daemonruntime.AutoStartMarkerEnv, tc.marker)

			originalTelemetry := newTelemetryReporter
			newTelemetryReporter = func(telemetry.Options) telemetry.Client {
				return &clitest.FakeTelemetryReporter{}
			}
			t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

			readStderr, writeStderr, err := os.Pipe()
			require.NoError(t, err)
			originalStderr := os.Stderr
			os.Stderr = writeStderr
			t.Cleanup(func() {
				os.Stderr = originalStderr
				_ = writeStderr.Close()
				_ = readStderr.Close()
			})
			ready := make(chan struct{})
			go func() {
				scanner := bufio.NewScanner(readStderr)
				for scanner.Scan() {
					if strings.HasPrefix(scanner.Text(), "kata daemon: listening on ") {
						close(ready)
						_, _ = io.Copy(io.Discard, readStderr)
						return
					}
				}
			}()

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
			t.Cleanup(func() {
				cancel()
				select {
				case runErr := <-done:
					if runErr != nil && !errors.Is(runErr, context.Canceled) {
						t.Errorf("daemon did not stop cleanly: %v", runErr)
					}
				case <-time.After(3 * time.Second):
					t.Error("daemon did not stop after context cancellation")
				}
			})

			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("daemon did not publish its runtime record")
			}
			namespace, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
			require.NoError(t, err)
			body, err := os.ReadFile(runtimePath) //nolint:gosec // test-owned KATA_HOME
			require.NoError(t, err)
			var record kitdaemon.RuntimeRecord
			require.NoError(t, json.Unmarshal(body, &record))

			assert.NotEmpty(t, record.Metadata["web_origin"])
			if tc.marker == "1" {
				assert.Equal(t, "1", record.Metadata["autostart"])
			} else {
				assert.NotContains(t, record.Metadata, "autostart")
			}
			assert.Equal(t, "true", record.Metadata["web_origin_stable"])
			index, err := os.ReadFile("../../../internal/web/dist/index.html") //nolint:gosec // Repository fixture compiled into this test.
			require.NoError(t, err)
			want := "loopback,sse,placeholder-assets"
			if strings.Contains(string(index), `name="kata-web-distribution" content="production"`) {
				want = "loopback,sse"
			}
			assert.Equal(t, want, record.Metadata["web_capabilities"])
			if runtime.GOOS != "windows" {
				runtimeStat, statErr := os.Stat(runtimePath)
				require.NoError(t, statErr)
				assert.Equal(t, os.FileMode(0o644), runtimeStat.Mode().Perm())
			}

		})
	}
}

func TestDaemonRuntimeWebMetadata_TokenProtectedReadonlyAllowsLoopbackSession(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "example-token")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")

	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client {
		return &clitest.FakeTelemetryReporter{}
	}
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", true, false) }()

	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	waitForRuntimeRecord(t, runtimePath, func(record daemonRuntimeRecordJSON) bool {
		return record.Metadata["web_origin"] != ""
	})

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("daemon did not stop cleanly: %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after context cancellation")
	}
}

func TestWebAuthenticationModeAdvertisesOnlyUsableSessionIssuers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		insecureReadonly bool
		allowLocal       bool
		allowProxy       bool
		token            string
		want             string
	}{
		{name: "direct loopback", allowLocal: true, want: "loopback"},
		{name: "trusted proxy", allowProxy: true, want: "proxy"},
		{name: "daemon token", token: "example-token", want: "login"},
		{name: "anonymous readonly", insecureReadonly: true, want: "readonly"},
		{name: "no session issuer", want: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, webAuthenticationMode(
				tc.insecureReadonly, tc.allowLocal, tc.allowProxy, tc.token,
			))
		})
	}
}

func TestRuntimeEndpointForListener_UsesActualTCPPort(t *testing.T) {
	ep := kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:0"}
	l, err := ep.Listen()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	got := runtimeEndpointForListener(ep, l)

	require.NotEqual(t, ep.Address, got.Address)
	host, port, err := net.SplitHostPort(got.Address)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", host)
	assert.NotEqual(t, "0", port)
}

func TestRuntimeEndpointForListener_KeepsExplicitTCPAddress(t *testing.T) {
	ep := kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:0"}
	l, err := ep.Listen()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	_, actualPort, err := net.SplitHostPort(runtimeEndpointForListener(ep, l).Address)
	require.NoError(t, err)
	explicit := kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:" + actualPort}

	assert.Equal(t, explicit, runtimeEndpointForListener(explicit, l))
}

func TestEnsureDaemon_ReturnsExistingURL(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	tmp := clitest.SetupKataEnv(t)

	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	require.NoError(t, clitest.WriteRuntimeFor(tmp, addr))

	url, err := cli.EnsureDaemon(t.Context())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(url, "http://"))
}

type recordingGitHubSyncDaemonRunner struct {
	mu        sync.Mutex
	runCalled chan struct{}
	closed    bool
}

func (r *recordingGitHubSyncDaemonRunner) Run(ctx context.Context) error {
	r.mu.Lock()
	if !r.closed {
		close(r.runCalled)
		r.closed = true
	}
	r.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (r *recordingGitHubSyncDaemonRunner) wasRun() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

func newDaemonGitHubSyncStore(t *testing.T) (*sqlitestore.Store, db.Project, db.IssueSyncBinding) {
	t.Helper()
	store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
		ProjectID:       project.ID,
		Provider:        "github",
		SourceKey:       "github:R_example_repo",
		RemoteID:        "R_example_repo",
		DisplayName:     "example-owner/example-repo",
		Config:          realdaemon.MustCmdGitHubSyncConfig(t, "github.com", "example-owner", "example-repo", 101),
		IntervalSeconds: 300,
	})
	require.NoError(t, err)
	return store, project, binding
}

type daemonGitHubSyncFetcher struct {
	mu                sync.Mutex
	repo              githubsync.Repository
	issues            []githubsync.Issue
	comments          map[int][]githubsync.Comment
	repositoryCalls   int64
	blockRepository   chan struct{}
	releaseRepository chan struct{}
	blockOnce         sync.Once
}

func newDaemonGitHubSyncFetcher(binding db.IssueSyncBinding) *daemonGitHubSyncFetcher {
	return &daemonGitHubSyncFetcher{
		repo: githubsync.Repository{
			NodeID:   binding.RemoteID,
			ID:       101,
			FullName: binding.DisplayName,
		},
		comments: map[int][]githubsync.Comment{},
	}
}

func (f *daemonGitHubSyncFetcher) Repository(ctx context.Context, _, _, _ string) (githubsync.Repository, error) {
	f.mu.Lock()
	f.repositoryCalls++
	f.mu.Unlock()
	if f.blockRepository != nil {
		f.blockOnce.Do(func() {
			f.blockRepository <- struct{}{}
			select {
			case <-ctx.Done():
			case <-f.releaseRepository:
			}
		})
	}
	return f.repo, nil
}

func (f *daemonGitHubSyncFetcher) Issues(_ context.Context, _ githubsync.Binding, _ *time.Time) ([]githubsync.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]githubsync.Issue(nil), f.issues...), nil
}

func (f *daemonGitHubSyncFetcher) Comments(_ context.Context, _ githubsync.Binding, issueNumber int) ([]githubsync.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]githubsync.Comment(nil), f.comments[issueNumber]...), nil
}

func (f *daemonGitHubSyncFetcher) RepositoryComments(_ context.Context, _ githubsync.Binding, _ *time.Time) (map[int][]githubsync.Comment, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.comments, true, nil
}

func (f *daemonGitHubSyncFetcher) ParentData(_ context.Context, _ githubsync.Binding, _ githubsync.ParentRequest) (githubsync.ParentData, error) {
	return githubsync.ParentData{}, nil
}

func (f *daemonGitHubSyncFetcher) repositoryCallCount() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repositoryCalls
}

func daemonGitHubSyncIssue(id int64, number int, title string) githubsync.Issue {
	ts := time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)
	return githubsync.Issue{
		ID:        id,
		NodeID:    "I_example",
		Number:    number,
		HTMLURL:   "https://github.com/example-owner/example-repo/issues/1",
		Title:     title,
		Body:      "body",
		State:     "open",
		User:      &githubsync.User{Login: "author"},
		CreatedAt: &ts,
		UpdatedAt: &ts,
	}
}

type recordingDaemonHookSink struct {
	mu     sync.Mutex
	events []db.Event
}

func (s *recordingDaemonHookSink) Enqueue(evt db.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, evt)
}

func (s *recordingDaemonHookSink) eventIDs() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int64, 0, len(s.events))
	for _, evt := range s.events {
		out = append(out, evt.ID)
	}
	return out
}

func startSleepProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	// t.Cleanup owns this process; t.Context() would kill it before that runs.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), os.Args[0], "-test.run=TestDaemonCommandSleepHelperProcess", "--") //nolint:gosec // test helper starts this test binary
	cmd.Env = append(os.Environ(), "KATA_DAEMON_CMD_SLEEP_HELPER=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case err := <-done:
			t.Logf("sleep helper exit: %v", err) // Tests also kill this process, so any status is valid.
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			t.Logf("sleep helper exit after kill: %v", <-done)
		}
	})
	_, err = bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err, "sleep helper did not install its stop watcher")
	return cmd
}

func TestDaemonCommandSleepHelperProcess(t *testing.T) {
	if os.Getenv("KATA_DAEMON_CMD_SLEEP_HELPER") != "1" {
		return
	}
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	ctx, cancel := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cleanup := installStopWatcher(ns.DBHash, cancel)
	fmt.Println("ready")
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	<-ctx.Done()
	require.True(t, cleanup(t.Context()))
	if os.Getenv("KATA_DAEMON_CMD_REMOVE_RECORD") != "" {
		path, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
		require.NoError(t, err)
		require.NoError(t, os.Remove(path))
	}
	os.Exit(0)
}

func writeRuntimePID(t *testing.T, home string, pid int) {
	t.Helper()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	// Record the process identity like a real daemon's runtime record. Without
	// it, liveness falls back to comparing the OS process creation time with
	// StartedAt, and Windows can stamp the child's creation after this
	// process's coarser time.Now reading, making a live child look reused.
	identity, ok := kitdaemon.ReadProcessIdentity(pid)
	require.True(t, ok)
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:               pid,
		ProcessIdentityV2: identity,
		Network:           "unix",
		Address:           filepath.Join(home, "daemon.sock"),
		Metadata:          map[string]string{"db_path": filepath.Join(home, "kata.db")},
		Version:           "v-test",
		StartedAt:         time.Now().UTC(),
	})
	require.NoError(t, err)
	// On Windows, daemon stop/reload signal via per-daemon named events that
	// a real daemon creates at startup (installStopWatcher/installReloadSource).
	// A faked daemon PID has none, so create them here; no-op on Unix, where
	// stop/reload deliver SIGTERM/SIGHUP straight to the PID.
	registerDaemonSignalEndpoints(t, ns.DBHash, pid)
}

func writeReusedRuntimePID(t *testing.T, home string, pid int) {
	t.Helper()
	identity, ok := kitdaemon.ReadProcessIdentity(pid)
	require.True(t, ok)
	encoded := string(identity)
	replacement := byte('0')
	if encoded[len(encoded)-1] == replacement {
		replacement = '1'
	}
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:               pid,
		ProcessIdentity:   identity,
		ProcessIdentityV2: kitdaemon.ProcessIdentity(encoded[:len(encoded)-1] + string(replacement)),
		Network:           "unix",
		Address:           filepath.Join(home, "daemon.sock"),
		StartedAt:         time.Now().UTC(),
	})
	require.NoError(t, err)
}

func TestExternalRootEventWakeUsesActualNativeEventsAndSkipsProjectionLoops(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "External root", Author: "tester",
	})
	require.NoError(t, err)
	binding, _, err := store.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "example-connector",
		ExternalRootKey: "root-1", ExternalAccountKey: "account-1", Actor: "tester",
		ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)

	broadcaster := httpd.NewEventBroadcaster()
	wakes := make(chan int64, 10)
	ctx, cancel := context.WithCancel(t.Context())
	workers := NewDaemonWorkerGroup()
	t.Cleanup(func() {
		cancel()
		// t.Context() is already canceled when cleanup runs.
		waitCtx, waitCancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
		defer waitCancel()
		require.True(t, workers.Wait(waitCtx))
	})
	startExternalRootEventWake(ctx, workers, store, broadcaster, func(id int64) { wakes <- id })
	for _, eventType := range []string{
		"issue.commented", "issue.comment_edited", "issue.updated",
		"issue.metadata_updated", "issue.closed", "issue.reopened",
	} {
		issueID := issue.ID
		broadcaster.Broadcast(httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
			Type: eventType, IssueID: &issueID, Actor: "operator",
		}})
	}
	issueID := issue.ID
	broadcaster.Broadcast(httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
		Type: "issue.metadata_changed", IssueID: &issueID, Actor: "operator",
	}})
	broadcaster.Broadcast(httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
		Type: "issue.updated", IssueID: &issueID, Actor: "connector:local-operator",
	}})
	broadcaster.Broadcast(httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
		Type: "issue.updated", IssueID: &issueID, Actor: "connector:example-connector",
		Payload: `{"source":{"connector_instance":"example-connector"}}`,
	}})

	for range 7 {
		select {
		case got := <-wakes:
			assert.Equal(t, binding.ID, got)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for external root wake")
		}
	}
	select {
	case extra := <-wakes:
		t.Fatalf("unexpected wake %d", extra)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; all seven wakes were already received, so any further wake is a duplicate
	}
}

func TestExternalRootEventWakeReconnectsAfterBroadcasterOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: project.ID, Title: "External root", Author: "tester",
		})
		require.NoError(t, err)
		binding, _, err := store.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
			ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "example-connector",
			ExternalRootKey: "root-1", ExternalAccountKey: "account-1", Actor: "tester",
			ReceiveCommentsAfter: time.Now().UTC(),
		})
		require.NoError(t, err)

		broadcaster := httpd.NewEventBroadcaster()
		firstWake := make(chan struct{})
		release := make(chan struct{})
		var wakeCount atomic.Int64
		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		defer func() {
			cancel()
			synctest.Wait()
			require.True(t, workers.Wait(t.Context()))
		}()
		startExternalRootEventWake(ctx, workers, store, broadcaster, func(id int64) {
			if id != binding.ID {
				return
			}
			if wakeCount.Add(1) == 1 {
				close(firstWake)
				<-release
			}
		})
		issueID := issue.ID
		msg := httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
			Type: "issue.updated", IssueID: &issueID, Actor: "operator",
		}}
		broadcaster.Broadcast(msg)
		synctest.Wait()
		select {
		case <-firstWake:
		default:
			t.Fatal("external root wake was not delivered")
		}
		for range 300 {
			broadcaster.Broadcast(msg)
		}
		close(release)
		synctest.Wait()
		require.GreaterOrEqual(t, wakeCount.Load(), int64(257))

		before := wakeCount.Load()
		broadcaster.Broadcast(msg)
		synctest.Wait()
		require.Greater(t, wakeCount.Load(), before)
	})
}

func TestExternalRootEventWakeReconnectsAndDiscardsQueuedEventsAfterReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: project.ID, Title: "External root", Author: "tester",
		})
		require.NoError(t, err)
		binding, _, err := store.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
			ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "example-connector",
			ExternalRootKey: "root-1", ExternalAccountKey: "account-1", Actor: "tester",
			ReceiveCommentsAfter: time.Now().UTC(),
		})
		require.NoError(t, err)

		broadcaster := httpd.NewEventBroadcaster()
		firstWake := make(chan struct{})
		secondWake := make(chan struct{})
		release := make(chan struct{})
		var wakeCount atomic.Int64
		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		defer func() {
			cancel()
			synctest.Wait()
			require.True(t, workers.Wait(t.Context()))
		}()
		startExternalRootEventWake(ctx, workers, store, broadcaster, func(id int64) {
			if id != binding.ID {
				return
			}
			switch wakeCount.Add(1) {
			case 1:
				close(firstWake)
				<-release
			case 2:
				close(secondWake)
			}
		})
		issueID := issue.ID
		msg := httpd.StreamMsg{Kind: "event", ProjectID: project.ID, Event: &db.Event{
			Type: "issue.updated", IssueID: &issueID, Actor: "operator",
		}}
		broadcaster.Broadcast(msg)
		synctest.Wait()
		select {
		case <-firstWake:
		default:
			t.Fatal("external root wake was not delivered")
		}
		broadcaster.Broadcast(httpd.StreamMsg{Kind: "reset", ResetID: 101, ProjectID: project.ID})
		broadcaster.Broadcast(msg)
		close(release)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, int64(1), wakeCount.Load(), "queued pre-reset event must not cross the reset boundary")

		broadcaster.Broadcast(msg)
		synctest.Wait()
		select {
		case <-secondWake:
		default:
			t.Fatal("event wake subscriber did not reconnect after reset")
		}
	})
}

func TestDaemonStartupFailureStopsExternalRootRunnerBeforeReturning(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	occupied, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, occupied.Close()) })
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = runDaemonWithListen(ctx, occupied.Addr().String(), false, false)
	require.Error(t, err)
	require.NoError(t, ctx.Err(),
		"runner shutdown must cancel before waiting when startup returns with a live parent context")
}

func TestDaemonAutoStartWiresExternalRootRunnerDrainAdmission(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	t.Setenv("KATA_AUTOSTART_IDLE_TIMEOUT", "10s")
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	originalRun := runExternalRootRunner
	captured := make(chan *rootbridge.Runner, 1)
	runExternalRootRunner = func(ctx context.Context, runner *rootbridge.Runner) error {
		captured <- runner
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { runExternalRootRunner = originalRun })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()

	select {
	case runner := <-captured:
		require.NotNil(t, runner.DrainAdmission)
		require.NotNil(t, runner.EventSinkFrom)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("external root runner was not started")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after context cancellation")
	}
}

func TestDaemonWithoutConnectorsStartsExternalRootRunnerForDurableBindings(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_REQUIRE_TOKEN_IDENTITY", "")
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	dbPath := filepath.Join(home, "kata.db")
	seed := realdaemon.OpenKataTestDB(t, dbPath)
	project, err := seed.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := seed.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Durable external root", Author: "tester",
	})
	require.NoError(t, err)
	binding, _, err := seed.CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "example-connector",
		ExternalRootKey: "root-1", ExternalAccountKey: "account-1", Actor: "tester",
		ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	inspect := realdaemon.OpenKataTestDB(t, dbPath)
	t.Cleanup(func() { require.NoError(t, inspect.Close()) })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
	// Cleanups run in reverse order: join the daemon before closing the
	// inspection store so their truncating WAL checkpoints cannot race.
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", runErr)
			}
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})

	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	waitForRuntimeRecord(t, runtimePath, nil)

	//nolint:kennlint // sleeptest: the daemon pauses the binding in its own database handle and sends no signal.
	require.Eventually(t, func() bool {
		stored, readErr := inspect.ExternalRootBindingByID(t.Context(), binding.ID)
		return readErr == nil && stored.Active && !stored.Enabled &&
			stored.PausedReason == "external_connector_missing"
	}, 3*time.Second, 10*time.Millisecond,
		"durable binding was not paused when its connector configuration was absent")
}

func TestDaemonStartsWithUnavailableConnectorAndServesRedactedStatus(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_REQUIRE_TOKEN_IDENTITY", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	missingCommand := filepath.Join(t.TempDir(), "example-missing-connector")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`
[[connector]]
id = "example-connector"
command = %q
`, missingCommand)), 0o600))
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", runErr)
			}
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop after context cancellation")
		}
	})

	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	record := waitForRuntimeRecord(t, runtimePath, func(record daemonRuntimeRecordJSON) bool {
		return record.Address != ""
	})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+record.Address+"/api/v1/connectors/example-connector", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	assert.Contains(t, string(body), `"healthy":false`)
	assert.NotContains(t, string(body), "example-missing-connector")
}

func TestDaemonGitHubSyncProgressTrackerReachesScheduledRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("KATA_GITHUB_SYNC_INTERVAL_MS", "25")
		store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "kata.db"))
		defer func() { _ = store.Close() }()
		fetcher := &daemonGitHubSyncFetcher{}
		runner := &recordingGitHubSyncDaemonRunner{runCalled: make(chan struct{})}
		var configs []githubsync.RunnerConfig
		orig := newGitHubSyncDaemonRunner
		newGitHubSyncDaemonRunner = func(cfg githubsync.RunnerConfig) issueSyncDaemonRunner {
			configs = append(configs, cfg)
			return runner
		}
		t.Cleanup(func() { newGitHubSyncDaemonRunner = orig })

		progress := githubsync.NewProgressTracker()
		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		wake := startGitHubSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(nil, hooks.NewNoop()), log.New(io.Discard, "", 0), progress)
		defer func() { cancel(); require.True(t, workers.Wait(t.Context())) }()

		synctest.Wait()
		require.True(t, runner.wasRun())
		require.Len(t, configs, 1)
		assert.Same(t, progress, configs[0].Progress)
		assert.Same(t, store, configs[0].Store)
		assert.Same(t, fetcher, configs[0].Fetcher)
		assert.Equal(t, 25*time.Millisecond, configs[0].Interval)
		assert.NotNil(t, configs[0].Wake)
		assert.NotNil(t, configs[0].EventSinkFrom)
		assert.NotNil(t, configs[0].Logger)
		require.NotNil(t, wake)
		require.NotPanics(t, wake)
	})
}

func TestDaemonNotionScheduledProgress(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := newRuntimeNotionRecordingStore(realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "runtime.db")), make(chan db.IssueSyncStatus, 1))
	defer func() { require.NoError(t, store.Close()) }()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	binding := runtimeNotionBinding(t, store, project.ID)
	fetcher := newRuntimeNotionFetcher()
	tracker := issuesync.NewProgressTracker()
	bcast := httpd.NewEventBroadcaster()
	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	gitHubProject, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	raw, err := githubsync.EncodeConfig(githubsync.Config{Host: "github.com", Owner: "example-owner", Repo: "example-repo", RepoID: 101})
	require.NoError(t, err)
	githubBinding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: gitHubProject.ID, Provider: "github", SourceKey: "github:R_exampleNode", RemoteID: "R_exampleNode", DisplayName: "example-owner/example-repo", Config: raw, IntervalSeconds: 300})
	require.NoError(t, err)
	githubFetcher := newDaemonGitHubSyncFetcher(githubBinding)
	githubFetcher.blockRepository = make(chan struct{}, 1)
	githubFetcher.releaseRepository = make(chan struct{})
	githubTracker := githubsync.NewProgressTracker()
	workers := NewDaemonWorkerGroup()
	startGitHubSyncRunner(ctx, workers, nil, store, githubFetcher, httpd.NewEventPublisher(bcast, hooks.NewNoop()), log.New(io.Discard, "", 0), githubTracker)
	wake := startNotionSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(bcast, hooks.NewNoop()), log.New(io.Discard, "", 0), tracker)
	defer func() { cancel(); require.True(t, workers.Wait(t.Context())) }()
	server := daemon.NewServer(httpd.Config{DB: store, NotionSyncFetcher: fetcher, NotionSyncProgress: tracker, GitHubSyncProgress: githubTracker, GitHubSyncFetcher: githubFetcher})
	waitRuntimeNotion(t, fetcher.sourceStarted)
	waitRuntimeNotion(t, githubFetcher.blockRepository)
	githubResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(githubResponse, newRuntimeNotionRequest(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issue-sync/github/status", gitHubProject.ID), nil))
	require.Equal(t, http.StatusOK, githubResponse.Code)
	var githubStatus runtimeNotionStatus
	require.NoError(t, json.Unmarshal(githubResponse.Body.Bytes(), &githubStatus))
	require.NotNil(t, githubStatus.Status.Progress)
	require.Equal(t, "repository", githubStatus.Status.Progress.Phase)
	status := readRuntimeNotionStatus(t, server.Handler(), project.ID)
	require.NotNil(t, status.Status.Progress)
	require.Equal(t, "source", status.Status.Progress.Phase)
	close(fetcher.releaseSource)
	waitRuntimeNotion(t, fetcher.contentStarted)
	status = readRuntimeNotionStatus(t, server.Handler(), project.ID)
	require.NotNil(t, status.Status.Progress)
	require.Equal(t, "content", status.Status.Progress.Phase)
	require.Zero(t, status.Status.Progress.Completed)
	durable, err := syncfixture.SingleIssueSyncStatus(ctx, store, project.ID)
	require.NoError(t, err)
	require.NotNil(t, durable.SyncStartedAt)
	require.Equal(t, *durable.SyncStartedAt, status.Status.Progress.StartedAt)
	once := httptest.NewRecorder()
	server.Handler().ServeHTTP(once, newRuntimeNotionPost(t.Context(), fmt.Sprintf("/api/v1/projects/%d/issue-sync/notion/once", project.ID), strings.NewReader(`{}`)))
	require.Equal(t, 409, once.Code, once.Body.String())
	require.Equal(t, status.Status.Progress, readRuntimeNotionStatus(t, server.Handler(), project.ID).Status.Progress)
	// Many wakeups coalesce and return while the active content read is blocked.
	wakeDone := make(chan struct{})
	go func() {
		for range 16 {
			wake()
		}
		close(wakeDone)
	}()
	waitRuntimeNotion(t, wakeDone)
	close(fetcher.releaseContent)
	committed := waitRuntimeNotionRecord(t, store.recorded)
	require.NotNil(t, committed.LastSuccessAt)
	// Drain after the committed success so Finish has removed live progress.
	cancel()
	require.True(t, workers.Wait(t.Context()))
	status = readRuntimeNotionStatus(t, server.Handler(), project.ID)
	require.Nil(t, status.Status.Progress)
	require.Equal(t, 1, status.Status.LastCreated)
	require.Nil(t, tracker.Snapshot(binding.ID, *durable.SyncStartedAt))
	select {
	case msg := <-sub.Ch:
		require.NotNil(t, msg.Event)
		require.Equal(t, "issue.created", msg.Event.Type)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "missing committed issue event")
	}
}
func TestDaemonNotionScheduledFactorySharesDependencies(t *testing.T) {
	store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "runtime.db"))
	defer func() { require.NoError(t, store.Close()) }()
	fetcher := newRuntimeNotionFetcher()
	tracker := issuesync.NewProgressTracker()
	runner := &recordingGitHubSyncDaemonRunner{runCalled: make(chan struct{})}
	var captured notionsync.RunnerConfig
	original := newNotionSyncDaemonRunner
	newNotionSyncDaemonRunner = func(cfg notionsync.RunnerConfig) issueSyncDaemonRunner { captured = cfg; return runner }
	defer func() { newNotionSyncDaemonRunner = original }()
	ctx, cancel := context.WithCancel(t.Context())
	workers := NewDaemonWorkerGroup()
	admission := activity.WaitableAdmission(func() (*activity.Lease, bool, <-chan struct{}) { return nil, false, nil })
	wake := startNotionSyncRunner(ctx, workers, admission, store, fetcher, httpd.NewEventPublisher(nil, hooks.NewNoop()), nil, tracker)
	defer func() { cancel(); require.True(t, workers.Wait(t.Context())) }()
	require.Same(t, tracker, captured.Progress)
	require.Same(t, fetcher, captured.Fetcher)
	require.Same(t, store, captured.Store)
	require.Equal(t, 30*time.Second, captured.Interval)
	require.NotNil(t, captured.DrainAdmission)
	require.NotNil(t, captured.EventSinkFrom)
	for range 10 {
		wake()
	}
	select {
	case <-captured.Wake:
	default:
		require.Fail(t, "wake was lost")
	}
	select {
	case <-captured.Wake:
		require.Fail(t, "wakeups did not coalesce")
	default:
	}
}

const runtimeNotionSourceID = "11111111-1111-1111-1111-111111111111"
const runtimeNotionDatabaseID = "22222222-2222-2222-2222-222222222222"

type runtimeNotionFetcher struct {
	sourceStarted, releaseSource, contentStarted, releaseContent chan struct{}
	sourceOnce, contentOnce                                      sync.Once
}

func newRuntimeNotionFetcher() *runtimeNotionFetcher {
	return &runtimeNotionFetcher{sourceStarted: make(chan struct{}), releaseSource: make(chan struct{}), contentStarted: make(chan struct{}), releaseContent: make(chan struct{})}
}
func (f *runtimeNotionFetcher) ForRun(context.Context) (notionsync.Session, error) { return f, nil }
func (f *runtimeNotionFetcher) DataSource(ctx context.Context, id string) (notionsync.DataSource, error) {
	f.sourceOnce.Do(func() { close(f.sourceStarted) })
	select {
	case <-f.releaseSource:
	case <-ctx.Done():
		return notionsync.DataSource{}, ctx.Err()
	}
	return notionsync.DataSource{ID: id, DatabaseID: runtimeNotionDatabaseID, Name: "Tasks", Properties: []notionsync.Property{
		{ID: "title", Name: "Task", Type: "title"}, {ID: "status", Name: "State", Type: "status", Options: []notionsync.Option{{ID: "done", Name: "Delivered"}}}, {ID: "people", Name: "Owner", Type: "people"},
	}}, nil
}
func (*runtimeNotionFetcher) Database(context.Context, string) (notionsync.Database, error) {
	return notionsync.Database{ID: runtimeNotionDatabaseID, DataSources: []notionsync.Option{{ID: runtimeNotionSourceID, Name: "Tasks"}}}, nil
}
func (*runtimeNotionFetcher) Pages(context.Context, notionsync.Config, *time.Time) ([]notionsync.Page, error) {
	return []notionsync.Page{{ID: "33333333-3333-3333-3333-333333333333", URL: "https://www.notion.so/33333333333333333333333333333333", DataSourceID: runtimeNotionSourceID, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}}, nil
}
func (f *runtimeNotionFetcher) Content(ctx context.Context, _ notionsync.Config, p notionsync.Page) (notionsync.PageContent, error) {
	f.contentOnce.Do(func() { close(f.contentStarted) })
	select {
	case <-f.releaseContent:
	case <-ctx.Done():
		return notionsync.PageContent{}, ctx.Err()
	}
	return notionsync.PageContent{Page: p, Title: "Scheduled task", Markdown: "Body"}, nil
}
func runtimeNotionBinding(t *testing.T, store db.Storage, projectID int64) db.IssueSyncBinding {
	t.Helper()
	raw, err := notionsync.EncodeConfig(notionsync.Config{DataSourceID: runtimeNotionSourceID, DatabaseID: runtimeNotionDatabaseID, TitlePropertyID: "title", StatusPropertyID: "status", AssigneePropertyID: "people", DoneStatusIDs: []string{"done"}})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: projectID, Provider: "notion", SourceKey: "notion:" + runtimeNotionSourceID, RemoteID: runtimeNotionSourceID, DisplayName: "Tasks", Config: raw, IntervalSeconds: 300})
	require.NoError(t, err)
	return binding
}

type runtimeNotionStatus struct {
	Status struct {
		State       string `json:"state"`
		LastCreated int    `json:"last_created"`
		Progress    *struct {
			Phase            string `json:"phase"`
			Completed, Total int
			StartedAt        time.Time `json:"started_at"`
		} `json:"progress"`
	} `json:"status"`
}

func readRuntimeNotionStatus(t *testing.T, handler http.Handler, projectID int64) runtimeNotionStatus {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, newRuntimeNotionRequest(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issue-sync/notion/status", projectID), nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var status runtimeNotionStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	return status
}
func waitRuntimeNotion(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "scheduled Notion worker did not reach upstream read")
	}
}

func TestNotionWorkerDrainAndShutdown(t *testing.T) {
	t.Run("admitted events fork during drain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "runtime.db"))
			defer func() { require.NoError(t, store.Close()) }()
			ctx, cancel := context.WithCancel(t.Context())
			workers := NewDaemonWorkerGroup()
			defer func() { cancel(); require.True(t, workers.Wait(t.Context())) }()
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			runtimeNotionBinding(t, store, project.ID)
			fetcher := newRuntimeNotionFetcher()
			close(fetcher.releaseSource)
			idle := make(chan struct{})
			controller := httpd.NewIdleController(time.Second, func() { close(idle) })
			controller.Start()
			sink := &runtimeNotionForkSink{children: make(chan *activity.Lease, 1)}
			wake := startNotionSyncRunner(ctx, workers, controller.WaitableDrainAdmission(), store, fetcher, httpd.NewEventPublisher(nil, sink), nil, issuesync.NewProgressTracker())
			synctest.Wait()
			select {
			case <-fetcher.contentStarted:
			default:
				require.FailNow(t, "content did not start")
			}
			time.Sleep(time.Second)
			synctest.Wait()
			require.Equal(t, httpd.IdleStateBlocked, controller.Snapshot().State)
			_, admitted, _ := controller.WaitableDrainAdmission()()
			require.False(t, admitted)
			wake()
			close(fetcher.releaseContent)
			synctest.Wait()
			status, err := syncfixture.SingleIssueSyncStatus(ctx, store, project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastSuccessAt)
			var child *activity.Lease
			select {
			case child = <-sink.children:
			default:
				require.FailNow(t, "committed event did not fork hook delivery")
			}
			require.Equal(t, httpd.IdleStateBlocked, controller.Snapshot().State)
			child.Release()
			synctest.Wait()
			select {
			case <-idle:
			default:
				require.Fail(t, "idle shutdown did not resume after event delivery")
			}
		})
	})
	t.Run("Retry-After canceled by shutdown", func(t *testing.T) {
		store := realdaemon.OpenKataTestDB(t, filepath.Join(t.TempDir(), "runtime.db"))
		defer func() { require.NoError(t, store.Close()) }()
		ctx, cancel := context.WithCancel(t.Context())
		workers := NewDaemonWorkerGroup()
		t.Cleanup(func() {
			cancel()
			// t.Context() is already canceled when cleanup runs.
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
			defer stopCancel()
			require.True(t, workers.Wait(stopCtx))
		})
		project, err := store.CreateProject(ctx, "example-project")
		require.NoError(t, err)
		runtimeNotionBinding(t, store, project.ID)
		waiting := make(chan struct{})
		var once sync.Once
		fetcher := notionsync.NewClient(notionsync.ClientConfig{TokenEnv: "EXAMPLE_NOTION_TOKEN", LookupEnv: func(key string) (string, bool) {
			assert.Equal(t, "EXAMPLE_NOTION_TOKEN", key)
			return "example-token", true
		}, Transport: clitest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"600"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}), Wait: func(ctx context.Context, d time.Duration) error {
			if d > 9*time.Minute {
				once.Do(func() { close(waiting) })
			}
			<-ctx.Done()
			return ctx.Err()
		}})
		startNotionSyncRunner(ctx, workers, nil, store, fetcher, httpd.NewEventPublisher(nil, hooks.NewNoop()), nil, issuesync.NewProgressTracker())
		waitRuntimeNotion(t, waiting)
		cancel()
		stopCtx, stopCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer stopCancel()
		require.True(t, workers.Wait(stopCtx))
	})
}

type runtimeNotionForkSink struct{ children chan *activity.Lease }

func (*runtimeNotionForkSink) Enqueue(db.Event) {}
func (s *runtimeNotionForkSink) EnqueueFrom(_ db.Event, acquire hooks.AcquireActivity) {
	child, ok := acquire()
	if ok {
		s.children <- child
	}
}

// Direct handler fixtures model a request accepted on the owner-local listener.
func newRuntimeNotionRequest(ctx context.Context, method, path string, body io.Reader) *http.Request {
	request := httptest.NewRequestWithContext(ctx, method, path, body)
	request.RemoteAddr = "127.0.0.1:12345"
	return request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}))
}

func newRuntimeNotionPost(ctx context.Context, path string, body io.Reader) *http.Request {
	request := newRuntimeNotionRequest(ctx, http.MethodPost, path, body)
	request.Header.Set("Content-Type", "application/json")
	return request
}

func TestDaemonNotionConfigFileClientSharedByEnableAndScheduling(t *testing.T) {
	scheduledSourceStarted := make(chan struct{})
	releaseScheduledSource := make(chan struct{})
	t.Setenv("KATA_NOTION_TOKEN", "default-example-token")
	t.Setenv("EXAMPLE_NOTION_TOKEN", "configured-example-token")
	configs := make(chan notionsync.RunnerConfig, 1)
	var client *notionsync.Client
	var sourceCalls atomic.Int32
	originalClient, originalRunner := newNotionSyncClient, newNotionSyncDaemonRunner
	newNotionSyncClient = func(cfg notionsync.ClientConfig) *notionsync.Client {
		assert.Equal(t, "EXAMPLE_NOTION_TOKEN", cfg.TokenEnv)
		cfg.Transport = clitest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") != "Bearer configured-example-token" {
				return nil, errors.New("wrong configured credential")
			}
			var body string
			switch req.URL.Path {
			case "/v1/data_sources/" + runtimeNotionSourceID:
				if sourceCalls.Add(1) == 2 {
					close(scheduledSourceStarted)
					select {
					case <-releaseScheduledSource:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				body = `{"object":"data_source","id":"11111111-1111-1111-1111-111111111111","parent":{"type":"database_id","database_id":"22222222-2222-2222-2222-222222222222"},"title":[{"plain_text":"Tasks"}],"properties":{"Task":{"id":"title","type":"title"},"State":{"id":"status","type":"status","status":{"options":[{"id":"done","name":"Delivered"}]}},"Owner":{"id":"people","type":"people"}}}`
			case "/v1/databases/" + runtimeNotionDatabaseID:
				body = `{"object":"database","id":"22222222-2222-2222-2222-222222222222","data_sources":[{"id":"11111111-1111-1111-1111-111111111111","name":"Tasks"}]}`
			case "/v1/data_sources/" + runtimeNotionSourceID + "/query":
				body = `{"object":"list","results":[],"has_more":false,"next_cursor":null}`
			default:
				return nil, errors.New("unexpected upstream path")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client = originalClient(cfg)
		return client
	}
	recorded := make(chan db.IssueSyncStatus, 1)
	newNotionSyncDaemonRunner = func(cfg notionsync.RunnerConfig) issueSyncDaemonRunner {
		cfg.Store = newRuntimeNotionRecordingStore(cfg.Store, recorded)
		configs <- cfg
		return originalRunner(cfg)
	}
	t.Cleanup(func() { newNotionSyncClient = originalClient; newNotionSyncDaemonRunner = originalRunner })
	base := startDaemonWithFederationConfig(t, "[notion_sync]\ntoken_env = \" EXAMPLE_NOTION_TOKEN \"\n")
	var cfg notionsync.RunnerConfig
	select {
	case cfg = <-configs:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "daemon did not construct scheduled runner")
	}
	require.Same(t, client, cfg.Fetcher)
	require.NotNil(t, cfg.Progress)
	httpClient := &http.Client{Timeout: 5 * time.Second}
	post := func(path, body string) []byte {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := httpClient.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, 200, response.StatusCode, string(raw))
		return raw
	}
	var created struct {
		Project struct {
			ID int64 `json:"id"`
		} `json:"project"`
	}
	require.NoError(t, json.Unmarshal(post("/api/v1/projects", `{"name":"example-project","actor":"user-a"}`), &created))
	require.NotZero(t, created.Project.ID)
	post(fmt.Sprintf("/api/v1/projects/%d/issue-sync/notion/enable", created.Project.ID), `{"config":{"data_source_id":"11111111-1111-1111-1111-111111111111","done_statuses":["Delivered"]}}`)
	waitRuntimeNotion(t, scheduledSourceStarted)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issue-sync/notion/status", base, created.Project.ID), nil)
	require.NoError(t, reqErr)
	statusResponse, err := httpClient.Do(req)
	require.NoError(t, err)
	var live runtimeNotionStatus
	require.NoError(t, json.NewDecoder(statusResponse.Body).Decode(&live))
	require.NoError(t, statusResponse.Body.Close())
	require.NotNil(t, live.Status.Progress)
	require.Equal(t, "source", live.Status.Progress.Phase)
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), cfg.Store, created.Project.ID)
	require.NoError(t, err)
	require.Equal(t, "source", cfg.Progress.Snapshot(binding.ID, live.Status.Progress.StartedAt).Phase)
	close(releaseScheduledSource)
	committed := waitRuntimeNotionRecord(t, recorded)
	require.NotNil(t, committed.LastSuccessAt)
	require.Equal(t, int32(2), sourceCalls.Load(), "enable and scheduled poll must use the configured client")
}

// runtimeNotionRecordingStore exposes the real durable completion to tests.
// It delegates all product storage behavior before signaling the observer.
type runtimeNotionRecordingStore struct {
	db.Storage
	db.IssueStatusReader
	db.IssueStatusWriter
	db.IssueStatusScanStore
	db.IssueStatusSummaryReader
	db.IssueStatusLocatorStore
	recorded chan db.IssueSyncStatus
}

func newRuntimeNotionRecordingStore(store db.Storage, recorded chan db.IssueSyncStatus) *runtimeNotionRecordingStore {
	return &runtimeNotionRecordingStore{
		Storage:                  store,
		IssueStatusReader:        store.(db.IssueStatusReader),
		IssueStatusWriter:        store.(db.IssueStatusWriter),
		IssueStatusScanStore:     store.(db.IssueStatusScanStore),
		IssueStatusSummaryReader: store.(db.IssueStatusSummaryReader),
		IssueStatusLocatorStore:  store.(db.IssueStatusLocatorStore),
		recorded:                 recorded,
	}
}

func (s *runtimeNotionRecordingStore) RecordIssueSyncSuccess(ctx context.Context, params db.IssueSyncSuccessParams) (db.IssueSyncStatus, error) {
	status, err := s.Storage.RecordIssueSyncSuccess(ctx, params)
	if err == nil {
		// The observer records completion without blocking worker shutdown when
		// another provider also completes during cancellation.
		select {
		case s.recorded <- status:
		default:
		}
	}
	return status, err
}
func (s *runtimeNotionRecordingStore) RecordIssueSyncError(ctx context.Context, params db.IssueSyncErrorParams) (db.IssueSyncStatus, error) {
	status, err := s.Storage.RecordIssueSyncError(ctx, params)
	if err == nil {
		// The observer records completion without blocking worker shutdown when
		// another provider also completes during cancellation.
		select {
		case s.recorded <- status:
		default:
		}
	}
	return status, err
}
func waitRuntimeNotionRecord(t *testing.T, recorded <-chan db.IssueSyncStatus) db.IssueSyncStatus {
	t.Helper()
	select {
	case status := <-recorded:
		return status
	case <-time.After(5 * time.Second):
		require.FailNow(t, "scheduled Notion worker did not record durable completion")
	}
	return db.IssueSyncStatus{}
}

func TestDaemonWiresSetupFinished(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "First issue", Author: "tester"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	captured := make(chan bool, 1)
	reporter := &clitest.FakeTelemetryReporter{}
	reporter.OnConfirmed = func(context.Context, posthog.Delivery) (posthog.Status, error) {
		reporter.Mu.Lock()
		defer reporter.Mu.Unlock()
		found := false
		for _, event := range reporter.Events {
			found = found || event.Event == "setup_finished"
		}
		captured <- found
		return posthog.StatusDelivered, nil
	}
	original := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return reporter }
	t.Cleanup(func() { newTelemetryReporter = original })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon did not stop cleanly: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("daemon did not stop after cancellation")
		}
	})
	select {
	case got := <-captured:
		require.True(t, got, "daemon reports setup_finished")
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not report setup_finished")
	}
}

func writeUnknownRuntimePID(t *testing.T, pid int) string {
	t.Helper()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	path, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID: pid, ProcessIdentityV2: "unverifiable", StartedAt: time.Now().UTC(),
		// Discovery probes this record, so name an address nothing listens on.
		Network: "tcp", Address: realdaemon.ClosedLoopbackAddr(t),
	})
	require.NoError(t, err)
	return path
}

func TestDaemonControlsSkipUnknownRecord(t *testing.T) {
	for _, action := range []string{"stop", "reload", "restart", "update"} {
		t.Run(action, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			unknown := startSleepProcess(t)
			unknownPID := unknown.Process.Pid
			path := writeUnknownRuntimePID(t, unknownPID)
			localPID := 0
			switch action {
			case "restart":
				original := startDetachedDaemon
				t.Cleanup(func() { startDetachedDaemon = original })
				startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
					return daemonStartOutput{Action: "started", PID: 4242, Address: "127.0.0.1:7777"}, nil
				}
			case "stop", "reload":
				local := startSleepProcess(t)
				localPID = local.Process.Pid
				writeRuntimePID(t, home, local.Process.Pid)
			}

			var stdout, stderr string
			var err error
			if action == "update" {
				var buf bytes.Buffer
				err = restartDaemonAfterUpdate(t.Context(), &buf, "", "v0.2.0")
				stderr = buf.String()
			} else {
				stdout, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", action)
			}

			require.NoError(t, err)
			if action == "stop" || action == "reload" {
				assert.Contains(t, stdout, "pid="+strconv.Itoa(localPID))
			}
			assert.Contains(t, stderr, fmt.Sprintf("skipping daemon pid=%d (unverifiable identity)\n", unknownPID))
			assert.FileExists(t, path)
		})
	}
}

// Daemon startup must not copy the launch contribution into background sync.
func TestDaemonLaunchContributionDoesNotReachBackgroundSync(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	t.Setenv("KATA_TEAMMATE", "launch-worker")
	store, _, _ := newDaemonGitHubSyncStore(t)
	t.Setenv("KATA_DB", store.Path())
	require.NoError(t, store.Close())
	started := make(chan context.Context, 1)
	originalRunner, originalTelemetry := newGitHubSyncDaemonRunner, newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	newGitHubSyncDaemonRunner = func(_ githubsync.RunnerConfig) issueSyncDaemonRunner {
		return &contributionSyncRunner{started: started}
	}
	t.Cleanup(func() { newGitHubSyncDaemonRunner, newTelemetryReporter = originalRunner, originalTelemetry })
	type contextMarker struct{}
	root := clitest.NewRootCmd()
	root.SetContext(context.WithValue(t.Context(), contextMarker{}, "preserved"))
	require.NoError(t, root.PersistentPreRunE(root, nil))
	ctx, cancel := context.WithCancel(root.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonProcess(ctx, "127.0.0.1:0", false, true, false, nil, io.Discard) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("daemon shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop after cancellation")
		}
	})
	var workerContext context.Context
	select {
	case workerContext = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("sync runner did not start")
	}
	require.Equal(t, "preserved", workerContext.Value(contextMarker{}))
	handle, present := selection.FromRequest(workerContext)
	require.True(t, present)
	require.Empty(t, handle, "daemon startup must clear the launch teammate before the sync runner starts")
	cancel()
	select {
	case <-workerContext.Done():
	case <-time.After(time.Second):
		t.Fatal("background sync did not stop after cancellation")
	}
	require.ErrorIs(t, workerContext.Err(), context.Canceled)
}

type contributionSyncRunner struct {
	started chan<- context.Context
}

func (r *contributionSyncRunner) Run(ctx context.Context) error {
	r.started <- ctx
	<-ctx.Done()
	return ctx.Err()
}

func TestDaemonStartsBackgroundWorkersAfterPublishingReadiness(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)

	originalRun := runExternalRootRunner
	runtimePresentAtStart := make(chan bool, 1)
	runExternalRootRunner = func(ctx context.Context, _ *rootbridge.Runner) error {
		_, statErr := os.Stat(runtimePath)
		runtimePresentAtStart <- statErr == nil
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { runExternalRootRunner = originalRun })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()

	select {
	case present := <-runtimePresentAtStart:
		assert.True(t, present, "runtime readiness file must be published before background workers start")
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("external root runner was not started")
	}
	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			require.ErrorIs(t, runErr, context.Canceled)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not stop after context cancellation")
	}
}

func TestDaemonDefersEmbeddingReconcilerAndTelemetryUntilReady(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("PORT", "")
	t.Setenv("KATA_AUTH_TOKEN", "")

	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Deferred startup issue", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, store.Close())

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)

	type workerObservation struct {
		name           string
		runtimePresent bool
	}
	observed := make(chan workerObservation, 8)
	record := func(name string) {
		_, statErr := os.Stat(runtimePath)
		observed <- workerObservation{name: name, runtimePresent: statErr == nil}
	}

	var embedCalled atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if embedCalled.CompareAndSwap(false, true) {
			record("embedding_reconciler")
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	t.Cleanup(provider.Close)
	configBody := fmt.Sprintf("[search.embeddings]\nbase_url=%q\nmodel=\"example-model\"\ndims=2\napi_key=\"example-secret\"\n", provider.URL)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(configBody), 0o600))

	reporter := &clitest.FakeTelemetryReporter{
		OnCapture: func(event string) {
			record("telemetry:" + event)
		},
		OnConfirmed: func(_ context.Context, _ posthog.Delivery) (posthog.Status, error) {
			record("telemetry:setup_finished")
			return posthog.StatusDelivered, nil
		},
	}
	originalTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return reporter }
	t.Cleanup(func() { newTelemetryReporter = originalTelemetry })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()

	want := map[string]bool{
		"embedding_reconciler":     false,
		"telemetry:daemon_started": false,
		"telemetry:daemon_active":  false,
		"telemetry:setup_finished": false,
	}
	deadline := time.After(5 * time.Second)
	for remaining := len(want); remaining > 0; {
		select {
		case obs := <-observed:
			seen, tracked := want[obs.name]
			if !tracked || seen {
				continue
			}
			want[obs.name] = true
			remaining--
			assert.Truef(t, obs.runtimePresent, "%s ran before runtime readiness file was published", obs.name)
		case <-deadline:
			cancel()
			t.Fatalf("timed out waiting for deferred workers; observed=%v", want)
		}
	}

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			require.ErrorIs(t, runErr, context.Canceled)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop after context cancellation")
	}
}

func TestSetupHooksDefersPrunerSeedUntilExplicitCall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook fixture requires POSIX /bin/sh")
	}
	home := clitest.SetupKataEnv(t)
	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const dbHash = "deferhook01"
	outputDir := filepath.Join(home, "hooks", dbHash, "output")
	require.NoError(t, os.MkdirAll(outputDir, 0o700))
	oldOut := filepath.Join(outputDir, "1.0.out")
	require.NoError(t, os.WriteFile(oldOut, bytes.Repeat([]byte("x"), 200), 0o600))

	scriptPath := filepath.Join(home, "echo-hook.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\nprintf '0123456789'\n"), 0o700)) //nolint:gosec // G306: owner-only executable hook script in test TempDir
	hooksTOML := fmt.Sprintf("[hooks]\noutput_disk_cap = 150\n\n[[hook]]\nevent = \"issue.created\"\ncommand = %q\nworking_dir = %q\n", scriptPath, home)
	hooksCfgPath := filepath.Join(home, "hooks.toml")
	require.NoError(t, os.WriteFile(hooksCfgPath, []byte(hooksTOML), 0o600))
	loaded, err := hooks.LoadStartup(hooksCfgPath)
	require.NoError(t, err)

	disp, _, err := setupHooks(store, dbHash, home, loaded, nil, os.Environ(), io.Discard)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutCtx, shutCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer shutCancel()
		require.NoError(t, disp.Shutdown(shutCtx))
	})

	// Run one small hook before SeedPruner: its 10-byte output is under the
	// 150-byte cap on its own, so 1.0.out stays on disk until SeedPruner walks
	// the pre-existing files and triggers the sweep. Wait for runs.jsonl rather
	// than 2.0.out because the runner creates 2.0.out before the hook exits.
	runsPath := filepath.Join(home, "hooks", dbHash, "runs.jsonl")
	disp.Enqueue(db.Event{ID: 2, Type: "issue.created", ProjectID: 1, ProjectName: "example-project"})
	//nolint:kennlint // sleeptest: Waiting for hook completion record on disk.
	require.Eventually(t, func() bool {
		data, readErr := os.ReadFile(runsPath) //nolint:gosec // G304: runs.jsonl path under test TempDir
		return readErr == nil && bytes.Contains(data, []byte(`"event_id":2`))
	}, 5*time.Second, 10*time.Millisecond)
	_, err = os.Stat(oldOut)
	require.NoError(t, err, "setupHooks must defer pruner seeding until SeedPruner is called")

	disp.SeedPruner(t.Context())
	//nolint:kennlint // sleeptest: AppendRun writes runs.jsonl right before AddRun updates the pruner.
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(oldOut)
		return os.IsNotExist(statErr)
	}, 5*time.Second, 10*time.Millisecond, "SeedPruner must total pre-existing files and prune oldest group over cap")
}

func TestDaemonStartRejectsInvalidServerConfig(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(clitest.UntrustedWebConfig), 0600))
	_, err := preflightDaemonStartup(t.Context(), "", false, false)
	require.ErrorContains(t, err, "web.public_origin")
}

func TestSetupHooksDropsConfiguredSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hook fixture requires POSIX /bin/sh")
	}
	home := clitest.SetupKataEnv(t)
	t.Setenv("PI_SESSION_ID", "launcher")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript.session_id_env]\npi = \"PI_SESSION_ID\"\n"), 0o600))
	script := filepath.Join(home, "session.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$PI_SESSION_ID\" > session\n"), 0o700)) //nolint:gosec // executable test hook
	path := filepath.Join(home, "hooks.toml")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "[[hook]]\nevent = \"issue.created\"\ncommand = %q\nworking_dir = %q\n", script, home), 0o600))
	loaded, err := hooks.LoadStartup(path)
	require.NoError(t, err)
	store := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	disp, _, err := setupHooks(store, "sessionhook", home, loaded, nil, os.Environ(), io.Discard)
	require.NoError(t, err)
	disp.Enqueue(db.Event{ID: 1, Type: "issue.created", ProjectID: 1, ProjectName: "example-project"})
	require.NoError(t, disp.Shutdown(t.Context()))
	//nolint:gosec // Test reads a file under its own temporary directory.
	data, err := os.ReadFile(filepath.Join(home, "session"))
	require.NoError(t, err)
	require.Empty(t, string(data))
}

func TestDaemonRestart_SelectedProfileHome(t *testing.T) {
	for _, scenario := range []string{"same home", "different home", "systemd", "missing home"} {
		t.Run(scenario, func(t *testing.T) {
			orig := startDetachedDaemon
			t.Cleanup(func() { startDetachedDaemon = orig })
			called := false
			startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
				called = true
				return daemonStartOutput{}, nil
			}

			var profile string
			switch scenario {
			case "systemd":
				profile, _ = olderProfile(t)
				require.NoError(t, os.WriteFile(filepath.Join(profile, "config.toml"), []byte("socket_activation = 'systemd'\n"), 0600))
			case "missing home":
				profile, _, _, _ = realdaemon.StoppedProfileCLI(t)
				require.NoError(t, os.RemoveAll(profile))
			default:
				clitest.ResetFlags(t)
				home := clitest.SetupKataEnv(t)
				t.Chdir(t.TempDir())
				profile = home
				if scenario == "different home" {
					profile = t.TempDir()
				}
				cfg := fmt.Sprintf(`active_daemon = "work"
[[daemon]]
name = "work"
local = true
home = %q
instance_uid = "01HZZZZZZZZZZZZZZZZZZZZZ01"
`, profile)
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600))
			}
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "restart")
			assert.Equal(t, scenario == "same home", called)
			if scenario == "same home" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, profile)
			for _, want := range []string{
				"run kata daemon diagnose with the profile selected and follow its next step",
				"only if it reports ready",
				"unset every KATA_* variable except KATA_HOME and the credential variables the profile's config.toml and credentials.toml use",
			} {
				assert.Contains(t, err.Error(), want)
			}
			assert.NotContains(t, err.Error(), "kata daemon restart")
		})
	}
}
