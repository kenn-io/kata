//go:build !windows

package commands

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
)

func TestExternalShowMarkdownRendererTimeoutKillsDescendant(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "spawn-descendant", filepath.Join(t.TempDir(), "ready"))
	// The timeout must fire, but only after the helper has had time to
	// spawn its descendant and signal readiness under parallel test load.
	renderer.Timeout = time.Second
	renderer.Grace = 50 * time.Millisecond

	errCh := make(chan error, 1)
	go func() {
		_, err := renderer.Render(t.Context(), cli.MarkdownDescription, "body", 80)
		errCh <- err
	}()

	pid := waitForHelperPID(t, renderer.Argv[len(renderer.Argv)-1])
	err := <-errCh
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireProcessGone(t, pid)
}

func TestExternalShowMarkdownRendererCancellationKillsDescendant(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	renderer := helperRenderer(t, "spawn-descendant", filepath.Join(t.TempDir(), "ready"))
	renderer.Grace = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	errCh := make(chan error, 1)
	go func() {
		_, err := renderer.Render(ctx, cli.MarkdownDescription, "body", 80)
		errCh <- err
	}()

	pid := waitForHelperPID(t, renderer.Argv[len(renderer.Argv)-1])
	cancel()
	err := <-errCh
	require.ErrorIs(t, err, context.Canceled)
	requireProcessGone(t, pid)
}

func TestExternalShowMarkdownRendererBoundsInheritedDescendantStdout(t *testing.T) {
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER", "1")
	t.Setenv("GO_WANT_SHOW_MARKDOWN_HELPER_DETACH", "1")
	renderer := helperRenderer(t, "spawn-descendant", filepath.Join(t.TempDir(), "ready"))
	// The timeout must fire, but only after the helper has had time to
	// spawn its descendant and signal readiness under parallel test load.
	renderer.Timeout = time.Second
	renderer.Grace = 50 * time.Millisecond

	errCh := make(chan error, 1)
	go func() {
		_, err := renderer.Render(t.Context(), cli.MarkdownDescription, "body", 80)
		errCh <- err
	}()

	pid := waitForHelperPID(t, renderer.Argv[len(renderer.Argv)-1])
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	// The detached descendant holds stdout open forever; the select only
	// needs to prove the pipe wait is bounded, not tightly timed.
	var err error
	select {
	case err = <-errCh:
	case <-time.After(10 * time.Second):
		t.Fatal("renderer did not return within 10s, suggests inherited descendant stdout blocked pipe wait")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func waitForHelperPID(t *testing.T, readyPath string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		//nolint:gosec // G304: readyPath is a test-owned path created under t.TempDir.
		data, err := os.ReadFile(readyPath)
		if err == nil {
			pid, err := strconv.Atoi(string(data))
			require.NoError(t, err)
			return pid
		}
		require.ErrorIs(t, err, fs.ErrNotExist)
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("renderer helper did not signal readiness")
	return 0
}

func requireProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("renderer descendant %d survived cancellation", pid)
}
