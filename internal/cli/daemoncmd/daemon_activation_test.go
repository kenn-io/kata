package daemoncmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/daemonruntime"
)

func requireActivationManagerRefusal(t *testing.T, err error, mode string) {
	t.Helper()
	require.ErrorContains(t, err, "socket_activation=")
	require.ErrorContains(t, err, "use "+mode)
	require.ErrorContains(t, err, "not kata daemon start/stop/restart")
}

func TestSocketActivationStoppedLifecycleGuards(t *testing.T) {
	mode := "systemd"
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = \""+mode+"\"\n"), 0600))
			old := startDetachedDaemon
			called := false
			startDetachedDaemon = func(context.Context, string, bool, bool, bool) (daemonStartOutput, error) {
				called = true
				return daemonStartOutput{}, nil
			}
			t.Cleanup(func() { startDetachedDaemon = old })
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", action)
			requireActivationManagerRefusal(t, err, mode)
			require.False(t, called, "manager-owned daemon must never be spawned")
		})
	}
}

func TestSocketActivationConfigSaveRefusesBeforeWrite(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	path := filepath.Join(home, "config.toml")
	original := []byte("socket_activation = \"systemd\"\n")
	require.NoError(t, os.WriteFile(path, original, 0600))
	err := writeDaemonConfigAndRestart(t.Context(), new(bytes.Buffer), path, original, true, []byte("socket_activation = \"systemd\"\nlisten = \"127.0.0.1:7777\"\n"))
	requireActivationManagerRefusal(t, err, "systemd")
	got, err := os.ReadFile(path) //nolint:gosec // G304: fixture config under the test-owned temporary home.
	require.NoError(t, err)
	require.Equal(t, original, got)
}

func TestSocketActivationUpdateLeavesStoppedManagedHomeStopped(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = \"systemd\"\n"), 0600))
	require.NoError(t, restartDaemonAfterUpdate(t.Context(), new(bytes.Buffer), "", "v1.0.0"))
}

func TestSocketActivationRejectsBindConflictBeforePreparation(t *testing.T) {
	for _, source := range []string{"cli", "config", "environment", "port"} {
		t.Run(source, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			for _, name := range []string{"KATA_DSN", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE", "KATA_AUTOSTART", "KATA_LISTEN", "KATA_WEB_LISTEN", "KATA_WEB_PUBLIC_ORIGIN", "KATA_MCP_ENABLED", "KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES", "PORT", daemonruntime.AutoStartMarkerEnv} {
				t.Setenv(name, "")
			}
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")
			var listen, configBody string
			conflict := "socket_activation conflicts with effective listen configuration"
			switch source {
			case "cli":
				listen = "100.64.0.5:7777"
			case "config":
				configBody = "listen = \"100.64.0.5:7777\"\n"
			case "environment":
				t.Setenv("KATA_LISTEN", "100.64.0.5:7777")
			case "port":
				t.Setenv("PORT", "7777")
				conflict = "socket_activation conflicts with eligible PORT listen configuration"
			}
			path := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("socket_activation = \"systemd\"\n"+configBody), 0600))
			_, err := preflightDaemonStartup(t.Context(), listen, false, false)
			require.ErrorContains(t, err, conflict)
			tokenPath := filepath.Join(home, "auth-token")
			_, err = os.Stat(tokenPath)
			require.ErrorIs(t, err, os.ErrNotExist, "conflicting activation must not bootstrap credentials")

			// With only manager ownership removed, the same exposed listener
			// must reach auth preparation and mint a persisted credential.
			require.NoError(t, os.WriteFile(path, []byte(configBody), 0600))
			startup, err := preflightDaemonStartup(t.Context(), listen, false, false)
			require.NoError(t, err)
			token, err := os.ReadFile(tokenPath) //nolint:gosec // G304: test-owned credential path.
			require.NoError(t, err)
			require.NotEmpty(t, strings.TrimSpace(string(token)))
			require.Equal(t, strings.TrimSpace(string(token)), startup.Config.Auth.Token)
		})
	}
}

func TestSocketActivationAutoStartIgnoresPORTAndRequiresManager(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_LISTEN", "")
	t.Setenv("PORT", "7777")
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = \"systemd\"\n"), 0600))
	_, err := preflightDaemonStartup(t.Context(), "", false, false)
	requireActivationManagerRefusal(t, err, "systemd")
}

func TestSocketActivationStoppedAdvice(t *testing.T) {
	t.Run("selected profile", func(t *testing.T) {
		home, _, _, _ := realdaemon.StoppedProfileCLI(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = 'systemd'\n"), 0600))
		out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "daemon", "diagnose", "--json")
		require.NoError(t, err)
		assertDiagnosticState(t, out, "stopped_local_profile")
		require.Contains(t, out, "systemctl --user start kata-managed.socket kata-managed.service")
		require.NotContains(t, out, "kata daemon recover")
	})
	for _, args := range [][]string{{"daemon", "diagnose"}, {"health"}} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = 'systemd'\n"), 0600))
			out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			message := string(out) + string(stderr)
			if err != nil {
				message += err.Error()
			}
			require.Contains(t, message, "systemctl --user start kata-managed.socket kata-managed.service")
			require.NotContains(t, message, "kata daemon start")
		})
	}
}
