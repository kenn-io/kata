package daemoncmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/version"
)

func TestDaemonDiagnoseStoppedProfileReadOnly(t *testing.T) {
	home, _, uid, projectUID := realdaemon.StoppedProfileCLI(t)
	marker := filepath.Join(home, "kata.db.import.lock")
	for _, mode := range []string{"--json", "--agent", ""} {
		args := []string{"daemon", "diagnose"}
		if mode != "" {
			args = append(args, mode)
		}
		out, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.NoError(t, err)
		assert.Contains(t, out, "stopped_local_profile")
		if mode == "--json" {
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &body))
			assert.Equal(t, home, body["home"])
			assert.Equal(t, uid, body["expected_instance_uid"])
			assert.Equal(t, uid, body["observed_instance_uid"])
			assert.Equal(t, projectUID, body["project_uid"])
			assert.Equal(t, "work", body["profile"])
		}
		assert.NotContains(t, out, "personal-token")
	}
	_, err := os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseReportsLivePrincipalCapabilities(t *testing.T) {
	for _, writable := range []bool{false, true} {
		t.Run(fmt.Sprint(writable), func(t *testing.T) {
			home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[auth]\ntoken=\"profile-token\"\n"), 0600))
			policy := "bootstrap"
			if writable {
				policy = "identity"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/ping" {
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
					return
				}
				assert.Equal(t, "Bearer profile-token", r.Header.Get("Authorization"))
				_, _ = fmt.Fprintf(w, `{"instance_uid":%q,"web_ui_capabilities":{"writable":%t,"actor_policy":%q}}`, uid, writable, policy)
			}))
			t.Cleanup(server.Close)
			profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
			require.NoError(t, err)
			ns, err := daemonruntime.NewNamespaceForHome(home, profile.StorageID)
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{Service: "kata", PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
			require.NoError(t, err)
			for _, mode := range []string{"--json", "--agent", ""} {
				args := []string{"daemon", "diagnose"}
				if mode != "" {
					args = append(args, mode)
				}
				out, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
				require.NoError(t, err)
				if mode == "--json" {
					var body map[string]any
					require.NoError(t, json.Unmarshal([]byte(out), &body))
					require.Equal(t, writable, body["writable"])
					require.Equal(t, policy, body["actor_policy"])
				} else {
					require.Contains(t, out, fmt.Sprint(writable))
					require.Contains(t, out, policy)
				}
				require.NotContains(t, out, "profile-token")
				require.NotContains(t, out, "personal-token")
			}
		})
	}
}

func TestDaemonDiagnoseRefusesWrongProjectRecovery(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "wrong_project")
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--json")
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseNeverAcceptsAnUnverifiedProjectAssertion(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprint(remote), func(t *testing.T) {
			clitest.SetupKataEnv(t)
			t.Chdir(t.TempDir())
			t.Setenv("KATA_SERVER", "")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			}))
			t.Cleanup(server.Close)
			if remote {
				t.Setenv("KATA_SERVER", server.URL)
			} else {
				ns, err := daemonruntime.NewNamespace()
				require.NoError(t, err)
				require.NoError(t, ns.EnsureDirs())
				_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
				require.NoError(t, err)
			}
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--json")
			require.NoError(t, err)
			assertDiagnosticState(t, out, "project_unverifiable")
		})
	}
}

func TestDaemonDiagnoseUnknownLoopbackStaysPinned(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	t.Setenv("KATA_SERVER", "http://127.0.0.1:1/secret-path?token=remote-secret")
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unknown_loopback_endpoint")
	assert.NotContains(t, out, "remote-secret")
	assert.NotContains(t, out, "secret-path")
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover")
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonStatusSelectedProfileDoesNotReportPersonalReady(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	personal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
	}))
	defer personal.Close()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(personal.URL, "http://")})
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	assert.Equal(t, cli.KindDaemonUnavail, clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail).Kind)
	var body struct {
		Daemons  []any          `json:"daemons"`
		Selected map[string]any `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	require.Len(t, body.Daemons, 1)
	assert.Equal(t, "stopped_local_profile", body.Selected["state"])
	assert.Equal(t, home, body.Selected["home"])
}

func TestDaemonStatusHumanScopesCurrentHomeAbsenceWithReadyProfile(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[auth]\ntoken=\"profile-token\"\n"), 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		_, _ = fmt.Fprintf(w, `{"instance_uid":%q,"web_ui_capabilities":{"writable":false,"actor_policy":"bootstrap"}}`, uid)
	}))
	t.Cleanup(server.Close)
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(home, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{Service: "kata", PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")

	require.NoError(t, err)
	assert.Contains(t, out, "Selected daemon: ready")
	assert.Contains(t, out, "No kata daemon is running in the current KATA_HOME.")
}

func TestDaemonStatusKeepsCurrentHomeListWhenSelectionIsInvalid(t *testing.T) {
	_, _, _, _ = realdaemon.StoppedProfileCLI(t)
	t.Setenv("KATA_HOME", t.TempDir())
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:7777"})
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
	var body struct {
		Daemons  []any          `json:"daemons"`
		Selected map[string]any `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	require.Len(t, body.Daemons, 1)
	require.Equal(t, "selection_error", body.Selected["state"])
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover")
	require.Error(t, err, "partial status must not allow recovery of another home")
}

func TestDaemonDiagnoseBoundsCurrentHomeStorageProbe(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_HTTP_TIMEOUT", "50ms")
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	release := make(chan struct{})
	defer close(release)
	defer func() { _ = listener.Close() }()
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			defer func() { _ = connection.Close() }()
			<-release
		}
	}()
	t.Setenv("KATA_DSN", fmt.Sprintf("postgres://profile_test@%s/example_db?sslmode=disable", listener.Addr()))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, _, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "diagnose", "--json")
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "a stalled database must not hold diagnosis past its configured budget")
	assertDiagnosticState(t, out, "unreadable_storage")
}

func TestDaemonHomeCommandsRejectDaemonSelectorBeforeEffects(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	for _, command := range []string{"start", "stop", "restart", "reload", "logs"} {
		_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "--daemon", "work", "daemon", command)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "KATA_HOME")
	}
	_, err := os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseMissingProfileStorage(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.Remove(filepath.Join(home, "kata.db")))
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "missing_profile_storage")
	_, err = os.Stat(filepath.Join(home, "kata.db"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func assertDiagnosticState(t *testing.T, body, state string) {
	t.Helper()
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &result))
	assert.Equal(t, state, result["state"])
}

func TestDaemonLocateStoppedProfileDoesNotStart(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate", "--json")
	require.Error(t, err)
	var target *cli.Error
	require.ErrorAs(t, err, &target)
	assert.Equal(t, "stopped_local_profile", target.Code)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// A daemon from before links were followed leaves its only record under the
// database path as typed.
func TestDaemonCommandsFindOlderDaemonBehindLinkedHome(t *testing.T) {
	linkTo := func(t *testing.T, target string) string {
		t.Helper()
		link := filepath.Join(t.TempDir(), "kata")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		return link
	}
	type linked struct {
		namespace   *daemonruntime.Namespace
		db          string
		instanceUID string
	}
	for name, setup := range map[string]func(*testing.T) linked{
		"default": func(t *testing.T) linked {
			home := linkTo(t, clitest.SetupKataEnv(t))
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))
			t.Setenv("KATA_SERVER", "")
			t.Chdir(t.TempDir())
			namespace, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			return linked{namespace: namespace, db: filepath.Join(home, "kata.db")}
		},
		"pinned profile": func(t *testing.T) linked {
			target, _, uid, _ := realdaemon.StoppedProfileCLI(t)
			home := linkTo(t, target)
			personal, err := config.KataHome()
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(personal, "config.toml"), fmt.Appendf(nil,
				"[[daemon]]\nname = \"work\"\nlocal = true\nhome = %q\ninstance_uid = %q\n", home, uid), 0o600))
			profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
			require.NoError(t, err)
			namespace, err := daemonruntime.NewNamespaceForHome(profile.Home, profile.StorageID)
			require.NoError(t, err)
			return linked{namespace: namespace, db: filepath.Join(home, "kata.db"), instanceUID: uid}
		},
	} {
		t.Run(name, func(t *testing.T) {
			clitest.ResetFlags(t)
			got := setup(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, got.instanceUID)
					return
				}
				_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			}))
			t.Cleanup(server.Close)
			typed := daemonruntime.TypedDataDir(got.namespace.DataDir, got.db)
			require.NotEmpty(t, typed)
			address := strings.TrimPrefix(server.URL, "http://")
			record := kitdaemon.NewRuntimeRecord("kata", version.Version, kitdaemon.Endpoint{Network: "tcp", Address: address})
			_, err := (kitdaemon.RuntimeStore{Dir: typed}).Write(record)
			require.NoError(t, err)

			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate")
			require.NoError(t, err)
			assert.Equal(t, address+"\n", out)
			out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
			require.NoError(t, err)
			assertDiagnosticState(t, out, "ready")
			out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "--agent", "daemon", "status")
			require.NoError(t, err)
			assert.Contains(t, out, "selected_state=ready ")
			// status lists the current home's daemons, never a profile's.
			if got.instanceUID == "" {
				assert.Contains(t, out, "status=running ")
				out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status")
				require.NoError(t, err)
				assert.Contains(t, out, "kata running at "+server.URL)
			}
			assert.NoDirExists(t, got.namespace.DataDir)
		})
	}
}

func TestHealthSelectedProfileDoesNotUsePersonalRuntime(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	personal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"schema_version":29,"uptime":"1s","db_path":"personal.db"}`)
	}))
	defer personal.Close()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(personal.URL, "http://")})
	require.NoError(t, err)
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "health", "--json")
	require.Error(t, err)
	var target *cli.Error
	require.ErrorAs(t, err, &target)
	assert.Equal(t, "stopped_local_profile", target.Code)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseEmptyCurrentHomeDoesNotInitialize(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "local_stopped")
	for _, name := range []string{"kata.db", "kata.db.import.lock", "runtime"} {
		_, err = os.Stat(filepath.Join(home, name))
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestDaemonStatusEmptyHomeDoesNotInitialize(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	_, _, _ = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	_, err := os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestHealthReadyProfileIncludesSelectedIdentity(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[auth]\ntoken = \"work-token\"\n"), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
		case "/api/v1/instance":
			assert.Equal(t, "Bearer work-token", r.Header.Get("Authorization"))
			_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
		case "/api/v1/health":
			assert.Equal(t, "Bearer work-token", r.Header.Get("Authorization"))
			_, _ = fmt.Fprint(w, `{"ok":true,"schema_version":29,"uptime":"1s","db_path":"work.db"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ns, err := daemonruntime.NewNamespaceForHome(home, config.DBHash(filepath.Join(home, "kata.db")))
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "health", "--json")
	require.NoError(t, err)
	var body struct {
		Selected map[string]any `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	assert.Equal(t, "ready", body.Selected["state"])
	assert.Equal(t, home, body.Selected["home"])
	assert.Equal(t, uid, body.Selected["observed_instance_uid"])
	assert.NotContains(t, out, "work-token")
	assert.NotContains(t, out, "personal-token")
	for _, mode := range []string{"--agent", "--format=human"} {
		out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "health", mode)
		require.NoError(t, err)
		if mode == "--agent" {
			assert.Contains(t, out, cli.AgentValue(home))
		} else {
			assert.Contains(t, out, home)
		}
		assert.Contains(t, out, uid)
	}
}

func TestDaemonDiagnoseWrongDatabaseRetainsObservedUID(t *testing.T) {
	home, _, observed, _ := realdaemon.StoppedProfileCLI(t)
	//nolint:gosec // KATA_HOME is the fixture temporary home.
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("KATA_HOME"), "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = "01HZZZZZZZZZZZZZZZZZZZZZ01"
`, home)), 0600))
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "wrong_database")
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, observed, result["observed_instance_uid"])
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover")
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseMissingProjectDoesNotCreate(t *testing.T) {
	home, workspace, _, _ := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"missing-project\"\n"), 0600))
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "stopped_local_profile")
	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "missing_project")
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01")
	require.Error(t, err)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"), db.ReadOnly())
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	projects, err := store.ListProjects(t.Context())
	require.NoError(t, err)
	for _, project := range projects {
		assert.NotEqual(t, "missing-project", project.Name)
	}
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseProjectReadFailureIsUnreadableStorage(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "ALTER TABLE projects RENAME TO unavailable_projects")
	require.NoError(t, err)
	require.NoError(t, store.Close())

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
}

func TestDaemonDiagnoseUnsupportedSchemaCannotRecover(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "UPDATE meta SET value=? WHERE key='schema_version'", fmt.Sprint(db.CurrentSchemaVersion()+1))
	require.NoError(t, err)
	require.NoError(t, store.Close())
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "version_mismatch")
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover")
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	version, err := sqlitestore.PeekSchemaVersion(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	assert.Equal(t, db.CurrentSchemaVersion()+1, version)
}

func TestDaemonDiagnoseCurrentHomeUnreadableSchema(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	uid := store.InstanceUID()
	_, err = store.ExecContext(t.Context(), "UPDATE meta SET value=? WHERE key='schema_version'", "unreadable")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
	assert.Contains(t, out, uid)
	assert.Contains(t, out, "restore access")
	assert.NotContains(t, out, "compatible binary")
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseCurrentHomeUnreadableDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(home, "kata.db"), []byte("not a sqlite database"), 0o600))

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")

	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
	assert.Contains(t, out, "restore access")
	assert.NotContains(t, out, "kata daemon start")
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDaemonDiagnoseCurrentHomeUnreadableIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "DELETE FROM meta WHERE key='instance_uid'")
	require.NoError(t, err)
	require.NoError(t, store.Close())

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
	assert.Contains(t, out, "restore access")
	assert.NotContains(t, out, "kata daemon start")
	_, err = os.Stat(filepath.Join(home, "runtime"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestHealthRespondingUnhealthyRemote(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q}`, version.Version)
			return
		}
		if r.URL.Path == "/api/v1/health" {
			_, _ = fmt.Fprint(w, `{"ok":false,"schema_version":1}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	t.Setenv("KATA_SERVER", server.URL)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "health", "--json")
	require.NoError(t, err)
	var result struct {
		OK       bool                `json:"ok"`
		Selected cli.DaemonDiagnosis `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.False(t, result.OK)
	assert.Equal(t, "remote", result.Selected.Kind)
	assert.Equal(t, "unhealthy", result.Selected.State)
	assert.Equal(t, server.URL, result.Selected.Endpoint)
}

func serveEarlierDaemon(t *testing.T, home, uid string) string {
	t.Helper()
	return serveProfileVersion(t, home, uid, "earlier-test-version")
}

func serveProfileVersion(t *testing.T, home, uid, v string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, v, os.Getpid())
	}))
	t.Cleanup(server.Close)
	ns, err := daemonruntime.NewNamespaceForHome(home, config.DBHash(filepath.Join(home, "kata.db")))
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
	return server.URL
}

func olderProfile(t *testing.T) (string, string) {
	t.Helper()
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	path := filepath.Join(home, "kata.db")
	store, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	older := db.CurrentSchemaVersion() - 1
	_, err = store.ExecContext(t.Context(), "UPDATE meta SET value=? WHERE key='schema_version'", fmt.Sprint(older))
	require.NoError(t, err)
	require.NoError(t, store.Close())
	return home, uid
}

func TestDaemonDiagnoseOlderProfileSocketAdviceAfterTimeout(t *testing.T) {
	home, uid := olderProfile(t)
	var instanceRequested atomic.Bool
	supervisedProfileDaemon(t, home, uid, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			instanceRequested.Store(true)
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":"earlier-test-version","pid":%d}`, os.Getpid())
	})
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = 'systemd'\n"), 0600))
	t.Setenv("KATA_HTTP_TIMEOUT", "200ms")
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	require.True(t, instanceRequested.Load())
	assertDiagnosticState(t, out, "version_mismatch")
	assert.Contains(t, out, "stop the systemd socket and service units that run this home's daemon, set the service unit to run this kata binary, reload systemd (systemctl daemon-reload, with --user for user units), and start both units again")
	assert.NotContains(t, out, "kata daemon stop")
	assert.NotContains(t, out, "kata daemon start")
}

func TestDaemonDiagnoseOlderProfileSchema(t *testing.T) {
	t.Run("stopped SQLite with leftover Postgres settings", func(t *testing.T) {
		home, _ := olderProfile(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[storage.postgres]\nmode = 'validate'\n"), 0600))
		out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
		require.NoError(t, err)
		assertDiagnosticState(t, out, "version_mismatch")
		assert.NotContains(t, out, "kata storage postgres migrate")
	})
	t.Run("running", func(t *testing.T) {
		home, uid := olderProfile(t)
		path := filepath.Join(home, "kata.db")
		older := db.CurrentSchemaVersion() - 1
		serveEarlierDaemon(t, home, uid)
		for _, mode := range []string{"--json", "--agent", "--format=human"} {
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", mode)
			require.NoError(t, err)
			assert.Contains(t, out, "version_mismatch")
			assert.Contains(t, out, "earlier-test-version")
			if mode == "--json" {
				var result cli.DaemonDiagnosis
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				assert.Equal(t, os.Getpid(), result.PID)
				assert.Equal(t, home, result.Home)
				assert.Contains(t, result.NextAction, home)
				assert.Contains(t, result.NextAction, "unset every KATA_* variable except KATA_HOME and the credential variables the profile's config.toml and credentials.toml use")
				assert.Contains(t, result.NextAction, "kata daemon stop")
				assert.Contains(t, result.NextAction, "kata daemon start")
				continue
			}
			assert.Contains(t, out, fmt.Sprintf("pid=%d", os.Getpid()))
			for _, want := range []string{home, "kata daemon stop", "kata daemon start"} {
				if mode == "--agent" {
					want = strings.Trim(cli.AgentValue(want), "\"")
				}
				assert.Contains(t, out, want)
			}
		}
		got, err := sqlitestore.PeekSchemaVersion(t.Context(), path)
		require.NoError(t, err)
		assert.Equal(t, older, got)
	})
}

func TestDaemonDiagnoseLiveVersionMismatchDoesNotStop(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	url := serveEarlierDaemon(t, home, uid)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "version_mismatch")
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/api/v1/ping", nil)
	require.NoError(t, reqErr)
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
}

func TestDaemonDiagnoseWrongLiveDatabaseReportsLiveUID(t *testing.T) {
	const observed = "01HZZZZZZZZZZZZZZZZZZZZZ01"
	for _, schema := range []string{"current", "older"} {
		t.Run(schema, func(t *testing.T) {
			if schema == "older" {
				home, _ := olderProfile(t)
				serveEarlierDaemon(t, home, observed)
			} else {
				home, _, _, _ := realdaemon.StoppedProfileCLI(t)
				serveProfileVersion(t, home, observed, version.Version)
			}
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
			require.NoError(t, err)
			var result cli.DaemonDiagnosis
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, "wrong_database", result.State)
			assert.Equal(t, observed, result.ObservedInstanceUID)
			assert.NotContains(t, out, "kata daemon stop")
		})
	}
}

func TestDaemonInspectionDoesNotRepairCurrentHomeRuntimePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	for _, command := range []string{"status", "diagnose"} {
		require.NoError(t, os.Chmod(ns.DataDir, 0755)) //nolint:gosec // Deliberately non-private regression fixture.
		_, _, _ = clitest.ExecuteRootCapture(t, t.Context(), "daemon", command, "--json")
		info, err := os.Stat(ns.DataDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0755), info.Mode().Perm(), command)
	}
}

func TestLocalProfileLocateRetainsConfiguredSource(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
	}))
	t.Cleanup(server.Close)
	ns, err := daemonruntime.NewNamespaceForHome(home, config.DBHash(filepath.Join(home, "kata.db")))
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
	for _, selector := range []string{"workspace", "active", "explicit"} {
		t.Run(selector, func(t *testing.T) {
			args := []string{"daemon", "locate", "--json"}
			if selector == "active" {
				configPath, err := config.DaemonConfigPath()
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("active_daemon=\"work\"\n[[daemon]]\nname=\"work\"\nlocal=true\nhome=%q\ninstance_uid=%q\n", home, uid)), 0600))
				args = append(args, "--workspace", t.TempDir(), "--project", "spoke-project")
			} // The catalog active profile remains selected.
			if selector == "explicit" {
				args = append(args, "--daemon", "work")
			}
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			require.NoError(t, err)
			var result struct{ Source string }
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			want := "configured"
			if selector == "explicit" {
				want = "daemon_flag"
			}
			assert.Equal(t, want, result.Source)
		})
	}
}

func TestDaemonLocateDoesNotRequireCurrentHomeStorage(t *testing.T) {
	for _, contents := range []string{"missing project", "unreadable storage"} {
		t.Run(contents, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_SERVER", "")
			workspace := t.TempDir()
			t.Chdir(workspace)
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version=1\n[project]\nname=\"missing-project\"\n"), 0600))
			if contents == "missing project" {
				store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
				require.NoError(t, err)
				require.NoError(t, store.Close())
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(home, "kata.db"), []byte("not a sqlite database"), 0600))
			}
			addr, cleanup := realdaemon.PipeServer(t)
			t.Cleanup(cleanup)
			require.NoError(t, clitest.WriteRuntimeFor(home, addr))
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate", "--json")
			require.NoError(t, err)
			var result daemonLocateOutput
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, addr, result.Address)
		})
	}
}

func TestDaemonDefaultVersionDifferenceIsInformational(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":"earlier-test-version","pid":%d}`, os.Getpid())
	}))
	t.Cleanup(server.Close)
	require.NoError(t, clitest.WriteRuntimeFor(home, strings.TrimPrefix(server.URL, "http://")))
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "ready")
	assert.Contains(t, out, "earlier-test-version")
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate", "--json")
	require.NoError(t, err)
}

func TestDaemonSelectionErrorExplainsRoutingFailure(t *testing.T) {
	realdaemon.StoppedProfileCLI(t)
	t.Setenv("KATA_HOME", t.TempDir())
	for _, mode := range []string{"--json", "--agent", "--format=human"} {
		out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", mode)
		require.NoError(t, err)
		assert.Contains(t, out, "selection_error")
		assert.Contains(t, out, "named daemon not found")
		assert.Contains(t, out, "work")

		out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", mode)
		assert.Equal(t, cli.KindValidation, clitest.RequireCLIError(t, err, cli.ExitValidation).Kind)
		assert.Contains(t, out, "selection_error")
		assert.Contains(t, out, "named daemon not found")
		assert.Contains(t, out, "work")
	}
}

func TestDaemonDiagnoseFederationReadFailureIsUnreadableStorage(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "ALTER TABLE federation_bindings RENAME TO unavailable_bindings")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
	assert.Contains(t, out, "federation_bindings")
}

func TestDaemonRunningProfileDoesNotRequireProject(t *testing.T) {
	home, workspace, uid, _ := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version=1\n[project]\nname=\"missing-project\"\n"), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
	}))
	t.Cleanup(server.Close)
	ns, err := daemonruntime.NewNamespaceForHome(home, config.DBHash(filepath.Join(home, "kata.db")))
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
	for _, command := range []string{"diagnose", "recover", "locate"} {
		out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", command, "--json")
		require.NoError(t, err)
		if command != "locate" {
			assertDiagnosticState(t, out, "ready")
			var result map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			assert.Equal(t, "missing_project", result["project_state"])
		}
	}
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover", "--expect-project-uid", "01HZZZZZZZZZZZZZZZZZZZZZ01")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing_project")
}

// A supervised profile's runtime record can outlive its listener while the
// service manager restarts it. Recover must wait through that gap once the
// storage, schema, and project checks pass.
func TestDaemonRecoverWaitsThroughSupervisedRestartGap(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	var pings atomic.Int32
	supervisedProfileDaemon(t, home, uid, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			if pings.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
	})
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"ready"`)
	assert.GreaterOrEqual(t, pings.Load(), int32(2))
}

// Waiting through a restart gap must not hide a credential failure.
func TestDaemonRecoverRejectsSupervisedAuthFailureWithoutWaiting(t *testing.T) {
	home, _, uid, _ := realdaemon.StoppedProfileCLI(t)
	supervisedProfileDaemon(t, home, uid, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := clitest.ExecuteRootCapture(t, ctx, "daemon", "recover")
	require.ErrorContains(t, err, "authentication failed")
}

// supervisedProfileDaemon publishes handler as the runtime of a profile home
// whose service manager owns startup.
func supervisedProfileDaemon(t *testing.T, home, uid string, handler http.HandlerFunc) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart = false\n"), 0600))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(home, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{Service: "kata", PID: os.Getpid(), Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
	require.NoError(t, err)
}

func TestDaemonDiagnoseSecondPing(t *testing.T) {
	for _, tc := range []struct {
		name, catalog, end string
		profile            bool
	}{
		{name: "current home"},
		{name: "named local", catalog: "work"},
		{name: "canceled", end: "cancel"},
		{name: "profile", profile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := ""
			uid := ""
			if tc.profile {
				home, _, uid, _ = realdaemon.StoppedProfileCLI(t)
			} else {
				home = clitest.SetupKataEnv(t)
			}
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_DSN", "")
			t.Chdir(t.TempDir())
			clitest.ResetFlags(t)
			cli.Flags.Daemon = tc.catalog
			if tc.catalog != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[[daemon]]\nname = 'work'\nlocal = true\n"), 0600))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var pings atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
					return
				}
				if pings.Add(1) == 1 {
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
					return
				}
				if tc.end == "cancel" {
					cancel()
				}
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
			}))
			t.Cleanup(server.Close)
			ns, err := daemonruntime.NewNamespace()
			require.NoError(t, err)
			if tc.profile {
				profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
				require.NoError(t, err)
				ns, err = daemonruntime.NewNamespaceForHome(home, profile.StorageID)
				require.NoError(t, err)
			}
			require.NoError(t, ns.EnsureDirs())
			record := kitdaemon.NewRuntimeRecord("kata", version.Version, kitdaemon.Endpoint{Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(record)
			require.NoError(t, err)
			var result cli.DaemonDiagnosis
			if tc.profile {
				out, _, err := clitest.ExecuteRootCapture(t, ctx, "--daemon", "work", "daemon", "diagnose", "--json")
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal([]byte(out), &result))
			} else {
				selection, err := client.InspectSelection(ctx, "", tc.catalog)
				require.NoError(t, err)
				result, _, err = cli.ProbeDaemonSelection(ctx, cli.SelectedDaemonDiagnosis(selection, ""), selection)
				require.NoError(t, err)
			}
			require.EqualValues(t, 2, pings.Load())
			require.Equal(t, "local_unreachable", result.State)
			if tc.end == "cancel" {
				require.Error(t, ctx.Err())
				assert.NotContains(t, result.NextAction, "kill")
				assert.NotContains(t, result.NextAction, "start it")
				assert.NotContains(t, result.NextAction, "service manager")
				return
			}
			assert.Equal(t, os.Getpid(), result.PID)
			assert.Contains(t, result.Message, "503")
			if tc.profile {
				assert.Contains(t, result.NextAction, "daemon recover")
			}
		})
	}
}

func TestDaemonDiagnoseStorageBusy(t *testing.T) {
	home, _ := olderProfile(t)
	path := filepath.Join(home, "kata.db")
	lock := flock.New(path + ".import.lock")
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	defer func() { _ = lock.Close() }()
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "storage_busy")
	for _, suffix := range []string{"-wal", "-shm"} {
		_, err = os.Stat(path + suffix)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	_, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "recover")
	require.ErrorContains(t, err, "wait for the storage migration or import")
	_ = clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	require.NoError(t, lock.Close())
	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "version_mismatch")
	require.NoError(t, os.Remove(path))
	locked, err = lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "storage_busy")
}

func TestDaemonDiagnoseMissingSymlinkTargetStorageBusy(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	path := filepath.Join(home, "kata.db")
	target := filepath.Join(t.TempDir(), "kata.db")
	require.NoError(t, os.Remove(path))
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	lock := flock.New(target + ".import.lock")
	require.NoError(t, lock.Lock())
	defer func() { _ = lock.Close() }()
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "storage_busy")
}

func TestDaemonDiagnoseCurrentHomeStorageBusy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())
	path := filepath.Join(home, "kata.db")
	store, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	lock := flock.New(path + ".import.lock")
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	defer func() { require.NoError(t, lock.Close()) }()
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	var result cli.DaemonDiagnosis
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, "storage_busy", result.State)
	assert.Equal(t, ns.DBHash, result.StorageID)
	assert.Contains(t, result.NextAction, "wait for the storage migration or import")
	for _, suffix := range []string{"-wal", "-shm"} {
		_, err = os.Stat(path + suffix)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestDaemonDiagnoseUpgradeBeginsDuringDiscovery(t *testing.T) {
	for _, tc := range []struct {
		profile, unreachable bool
	}{
		{profile: true},
		{profile: false},
		{profile: true, unreachable: true},
		{profile: false, unreachable: true},
	} {
		t.Run(fmt.Sprintf("profile=%t/unreachable=%t", tc.profile, tc.unreachable), func(t *testing.T) {
			var home, uid string
			if tc.profile {
				home, _, uid, _ = realdaemon.StoppedProfileCLI(t)
			} else {
				home = clitest.SetupKataEnv(t)
				t.Setenv("KATA_DSN", "")
				t.Setenv("KATA_SERVER", "")
				t.Chdir(t.TempDir())
				store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
				require.NoError(t, err)
				require.NoError(t, store.Close())
			}
			acquired := make(chan error, 1)
			lock := flock.New(filepath.Join(home, "kata.db.import.lock"))
			defer func() { _ = lock.Close() }()
			var once sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				once.Do(func() { acquired <- lock.Lock() })
				if tc.unreachable {
					http.Error(w, "unreachable", http.StatusServiceUnavailable)
					return
				}
				_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid()+1)
			}))
			defer server.Close()
			var ns *daemonruntime.Namespace
			var err error
			if tc.profile {
				cfg, resolveErr := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: home, InstanceUID: uid})
				require.NoError(t, resolveErr)
				ns, err = daemonruntime.NewNamespaceForHome(home, cfg.StorageID)
			} else {
				ns, err = daemonruntime.NewNamespace()
			}
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			record := kitdaemon.NewRuntimeRecord("kata", version.Version, kitdaemon.Endpoint{Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")})
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(record)
			require.NoError(t, err)
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
			require.NoError(t, err)
			select {
			case lockErr := <-acquired:
				require.NoError(t, lockErr)
			case <-time.After(5 * time.Second):
				t.Fatal("discovery did not reach the endpoint")
			}
			assertDiagnosticState(t, out, "storage_busy")
		})
	}
}

func TestDaemonDiagnoseIgnoresOtherDatabaseCutover(t *testing.T) {
	realdaemon.StoppedProfileCLI(t)
	path, err := config.KataDSN(t.Context())
	require.NoError(t, err)
	store, err := sqlitestore.Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	lock := flock.New(path + ".import.lock")
	require.NoError(t, lock.Lock())
	defer func() { _ = lock.Close() }()
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "stopped_local_profile")
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	assert.Equal(t, "work", body["profile"])
}

func TestDaemonDiagnoseAndStatusDuringInitialStartup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())

	path := filepath.Join(home, "kata.db")
	// Simulate a newly created SQLite file whose schema bootstrap has not
	// committed yet (no meta table).
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	releaseOwner, err := daemonruntime.AcquireStoreOwnerLock(t.Context(), daemonruntime.StoreOwnerLockPaths(ns.DataDir, path))
	require.NoError(t, err)
	t.Cleanup(releaseOwner)

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "local_stopped")

	statusOut, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "status", "--json")
	cliErr := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	assert.Equal(t, "local_stopped", cliErr.Code)
	var status struct {
		Selected struct {
			State string `json:"state"`
		} `json:"selected"`
	}
	require.NoError(t, json.Unmarshal([]byte(statusOut), &status))
	assert.Equal(t, "local_stopped", status.Selected.State)

	// Releasing the owner lock means no daemon is initializing storage, so the
	// uninitialized database file must report unreadable_storage again.
	releaseOwner()
	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "unreadable_storage")
}

func TestDaemonDiagnoseRenamedWorkspace(t *testing.T) {
	home, dir, _, uid := realdaemon.StoppedProfileCLI(t)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	project, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = store.AttachAlias(t.Context(), project.ID, "local://"+dir, "local")
	require.NoError(t, err)
	_, err = store.RenameProject(t.Context(), project.ID, "garden")
	require.NoError(t, err)
	replacement, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	require.NoError(t, store.Close())
	before, err := os.ReadFile(".kata.toml")
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", uid, "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "stopped_local_profile")
	assert.Contains(t, out, "garden")
	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", replacement.UID, "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "wrong_project")
	after, err := os.ReadFile(".kata.toml")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestDaemonDiagnoseGitAliasWithoutProjectFile(t *testing.T) {
	home, dir, _, uid := realdaemon.StoppedProfileCLI(t)
	require.NoError(t, os.Remove(".kata.toml"))
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", "https://github.com/example-org/spoke-project.git")
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	project, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	disc, err := config.DiscoverPaths(dir)
	require.NoError(t, err)
	info, err := config.ComputeAliasIdentity(t.Context(), disc)
	require.NoError(t, err)
	_, err = store.AttachAlias(t.Context(), project.ID, info.Identity, "git")
	require.NoError(t, err)
	require.NoError(t, store.Close())

	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--expect-project-uid", uid, "--json")
	require.NoError(t, err)
	assertDiagnosticState(t, out, "stopped_local_profile")
	assert.NoFileExists(t, ".kata.toml")
}
