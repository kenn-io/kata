//go:build !windows

package daemoncmd

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	embedlocal "go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv"
)

// The web UI's reason for a restart helper that dies without printing anything.
func TestSilentRestartHelperReason(t *testing.T) {
	clitest.ClearLocalEmbeddingsEnv(t)
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	for _, key := range []string{"PORT", "KATA_SERVER", "KATA_DSN", "KATA_AUTH_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv(daemonruntime.AutoStartMarkerEnv, "1")
	oldTelemetry := newTelemetryReporter
	newTelemetryReporter = func(telemetry.Options) telemetry.Client { return &clitest.FakeTelemetryReporter{} }
	t.Cleanup(func() { newTelemetryReporter = oldTelemetry })
	oldEndpoint, oldInstall := localEmbeddingsEndpoint, localEmbeddingsInstall
	t.Cleanup(func() { localEmbeddingsEndpoint, localEmbeddingsInstall = oldEndpoint, oldInstall })
	provider := testenv.NewEmbeddingServer(t, func(string) []float32 { return make([]float32, 384) })
	var installed atomic.Bool
	localEmbeddingsEndpoint = func(context.Context, embedlocal.Options) (string, error) {
		if !installed.Load() {
			return "", embedlocal.ErrNotFound
		}
		return provider.URL, nil
	}
	localEmbeddingsInstall = func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error) {
		installed.Store(true)
		return embedlocal.Installation{Executable: "/example/kennembed"}, nil
	}
	helper := filepath.Join(t.TempDir(), "kata")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nkill -9 $$\n"), 0o700)) //nolint:gosec // test-owned helper
	stubDaemonExecutable(t, func() (string, error) { return helper, nil })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemonWithListen(ctx, "127.0.0.1:0", false, false) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Error("daemon shutdown timed out")
		}
	})
	namespace, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	runtimePath, err := (kitdaemon.RuntimeStore{Dir: namespace.DataDir}).Path(os.Getpid())
	require.NoError(t, err)
	var record daemonRuntimeRecordJSON
	require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: observes the daemon's runtime publication
		body, err := os.ReadFile(runtimePath) // #nosec G304 -- isolated test runtime path
		return err == nil && json.Unmarshal(body, &record) == nil
	}, 5*time.Second, 10*time.Millisecond)
	client := &http.Client{Timeout: time.Second}
	request := func(method, path string, expected int, output any) {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+record.Address+path, strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, expected, response.StatusCode)
		if output == nil {
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			return
		}
		require.NoError(t, json.UnmarshalRead(response.Body, output))
	}
	var status api.LocalEmbeddingsStatus
	waitFor := func(ready func() bool) {
		require.Eventually(t, func() bool { //nolint:kennlint // sleeptest: observes the daemon's setup and helper
			status = api.LocalEmbeddingsStatus{}
			request("GET", "/api/v1/embeddings/local", 200, &status)
			return status.Job != nil && ready()
		}, 10*time.Second, 10*time.Millisecond)
	}
	request("POST", "/api/v1/embeddings/local", 202, nil)
	waitFor(func() bool { return status.Job.State == "restart" })
	request("POST", "/api/v1/embeddings/local/restart", 202, nil)
	waitFor(func() bool { return status.Job.Error != "" })

	reason, _, _ := strings.Cut(status.Job.Error, "; inspect ")
	assert.Equal(t, "restart failed: signal: killed", reason)
}
