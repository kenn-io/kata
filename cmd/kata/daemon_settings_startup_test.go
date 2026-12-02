package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemonruntime"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestDaemonReloadsSettingsSavedDuringStartup(t *testing.T) {
	home := setupKataEnv(t)
	t.Setenv("KATA_AUTH_TOKEN", "test-token")
	path := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("timezone = 'UTC'\n"), 0o600))
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	release, err := daemonruntime.AcquireStoreOwnerLock(t.Context(), daemonruntime.StoreOwnerLockPaths(ns.DataDir, filepath.Join(home, "kata.db")))
	require.NoError(t, err)
	held := true
	defer func() {
		if held {
			release()
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("daemon did not stop")
		}
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(ns.DataDir); return err == nil }, 5*time.Second, 10*time.Millisecond) //nolint:kennlint // sleeptest: wait for real daemon startup and filesystem I/O.
	folder := filepath.Join(home, "backups")
	data := fmt.Sprintf("timezone = 'Europe/Paris'\n[backup]\ndir = %q\ninterval = '1h'\nretain = '3'\n", folder)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	release()
	held = false
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	var record daemonRuntimeRecordJSON
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: wait for the real daemon to publish its runtime record.
		data, err := os.ReadFile(runtimePath) //nolint:gosec // The path comes from the test's private runtime directory.
		return err == nil && json.Unmarshal(data, &record) == nil
	}, 10*time.Second, 20*time.Millisecond)
	var settings api.DaemonSettings
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: wait for the real HTTP server to finish startup.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+record.Address+"/api/v1/daemon/settings", nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer test-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&settings) == nil && settings.Timezone == "Europe/Paris" && settings.Backup.Dir == folder
	}, 10*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: wait for the real backup worker's filesystem I/O.
		files, _ := filepath.Glob(filepath.Join(folder, ns.DBHash, "*.jsonl"))
		return len(files) > 0
	}, 10*time.Second, 20*time.Millisecond)
}
