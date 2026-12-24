//go:build windows

package issuecmd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"go.kenn.io/kata/internal/cli"
)

func TestExternalShowMarkdownRendererTimeoutBoundsInheritedDescendantStdout(t *testing.T) {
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

	pid := waitForWindowsHelperPID(t, renderer.Argv[len(renderer.Argv)-1])
	t.Cleanup(func() { killWindowsHelper(pid) })

	// The descendant holds stdout open forever; the select only needs to
	// prove the pipe wait is bounded, not tightly timed.
	var err error
	select {
	case err = <-errCh:
	case <-time.After(10 * time.Second):
		t.Fatal("renderer did not return within 10s, suggests inherited descendant stdout blocked pipe wait")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestExternalShowMarkdownRendererCancellationBoundsInheritedDescendantStdout(t *testing.T) {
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

	pid := waitForWindowsHelperPID(t, renderer.Argv[len(renderer.Argv)-1])
	t.Cleanup(func() { killWindowsHelper(pid) })

	cancel()
	// The descendant holds stdout open forever; the select only needs to
	// prove the pipe wait is bounded, not tightly timed.
	var err error
	select {
	case err = <-errCh:
	case <-time.After(10 * time.Second):
		t.Fatal("renderer did not return within 10s, suggests inherited descendant stdout blocked pipe wait")
	}
	require.ErrorIs(t, err, context.Canceled)
}

func waitForWindowsHelperPID(t *testing.T, readyPath string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(readyPath) //nolint:gosec // test-controlled path
		if err == nil {
			pid, err := strconv.Atoi(string(data))
			require.NoError(t, err)
			return pid
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			require.NoError(t, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("renderer helper did not signal readiness")
	return 0
}

func killWindowsHelper(pid int) {
	process, err := os.FindProcess(pid)
	if err == nil {
		_ = process.Kill()
		_ = process.Release()
	}
}
