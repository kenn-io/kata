package client

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestEnsureSocketActivationNeverSpawnsOrReplaces(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			home := setupKataEnv(t)
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "")
			stageStorageSchema(t, filepath.Join(home, "kata.db"), db.CurrentSchemaVersion())
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("socket_activation = \"systemd\"\n"), 0600))
			if live {
				_, addr := startMockDaemonPing(t, map[string]any{"ok": true, "service": "kata", "version": "old-build", "pid": os.Getpid()})
				require.NoError(t, writeRuntimeRecord(t, home, addr))
			}
			state := patchEnsureHooks(t, "new-build", "http://replacement-daemon")
			_, err := EnsureLocalRunningTarget(t.Context())
			require.Error(t, err)
			require.Zero(t, state.stopCalls, "manager-owned daemon must not be signaled")
			require.Zero(t, state.startCalls, "manager-owned daemon must not be spawned")
		})
	}
}

// With autostart = false, a stopped socket-activated home has no supervisor
// that a plain local selection can wake. The client must say how to start its
// units, keeping the selection, instead of waiting out the startup limit.
func TestSupervisedSocketActivationStoppedFailsFast(t *testing.T) {
	const body = "autostart = false\nsocket_activation = \"systemd\"\n"
	cases := map[string]func(t *testing.T) error{
		"current home": func(t *testing.T) error {
			home := setupKataEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600))
			_, err := ensureLocalRunningTarget(t.Context())
			return err
		},
		"profile": func(t *testing.T) error {
			profile, root := localProfileFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte(body), 0600))
			selection, err := InspectSelection(t.Context(), root, "")
			require.NoError(t, err)
			_, err = ensureLocalProfile(t.Context(), selection)
			return err
		},
	}
	for name, ensure := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				err := ensure(t)
				require.Less(t, time.Since(started), daemonStartupWait)
				require.ErrorContains(t, err, `socket_activation="systemd"`)
				require.ErrorContains(t, err, "systemctl --user start kata-managed.socket kata-managed.service")
				require.NotContains(t, err.Error(), "KATA_SERVER")
			})
		})
	}
}
