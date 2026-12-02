//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestDaemonSettingsSignalPeer(t *testing.T) {
	if os.Getenv("KATA_TEST_SETTINGS_PEER") == "1" {
		cfg, err := config.ReadDaemonConfig()
		require.NoError(t, err)
		peer := newDaemonSettings(*cfg, "fedcba543210", func(config.BackupConfig) error { return nil })
		sigs, cleanup := installReloadSource(t.Context(), "fedcba543210")
		defer cleanup(context.Background())
		require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("KATA_HOME"), "peer-ready"), nil, 0o600))
		select {
		case <-sigs:
			require.NoError(t, peer.Reload())
			status, err := peer.Status(t.Context())
			require.NoError(t, err)
			fmt.Printf("%s %s\n", status.Timezone, status.Backup.Interval)
		case <-time.After(10 * time.Second):
			t.Fatal("peer did not receive reload")
		}
		return
	}
	home, _ := settingsHome(t, "timezone = 'UTC'\n")
	kataHome := filepath.Join(home, "kata")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDaemonSettingsSignalPeer$")
	child.Env = append(os.Environ(), "KATA_TEST_SETTINGS_PEER=1")
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	child.Stderr = os.Stderr
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(kataHome, "peer-ready")); return err == nil }, 5*time.Second, 20*time.Millisecond)
	dir := filepath.Join(kataHome, "runtime", "fedcba543210")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	_, err = (kitdaemon.RuntimeStore{Dir: dir}).Write(kitdaemon.RuntimeRecord{PID: child.Process.Pid, Network: "unix", Address: "peer", StartedAt: time.Now()})
	require.NoError(t, err)
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	s := newDaemonSettings(*cfg, "012345abcdef", func(config.BackupConfig) error { return nil })
	s.notifyPeers = func() { require.NoError(t, reloadPeerDaemons(kataHome)) }
	s.preparePeers = func(dir string, create bool) error { return preparePeerBackups(kataHome, dir, create) }
	zone := "Europe/Paris"
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: t.TempDir(), Interval: "6h"}})
	require.NoError(t, err)
	var gotZone, gotInterval string
	_, err = fmt.Fscan(stdout, &gotZone, &gotInterval)
	require.NoError(t, err)
	require.NoError(t, child.Wait())
	require.Equal(t, zone, gotZone)
	require.Equal(t, "6h", gotInterval)
}
