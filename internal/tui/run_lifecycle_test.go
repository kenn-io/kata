package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

// testTerminal is a pseudo-terminal installed as os.Stdin whose output the
// test can read once Run has returned.
type testTerminal struct {
	tty     *os.File
	mu      sync.Mutex
	output  bytes.Buffer
	drained chan struct{}
}

func openTestTerminal(t *testing.T) *testTerminal {
	t.Helper()
	terminal, tty, err := pty.Open()
	if errors.Is(err, pty.ErrUnsupported) {
		t.Skip("PTYs are unsupported on this platform")
	}
	require.NoError(t, err)
	require.NoError(t, pty.Setsize(terminal, &pty.Winsize{Rows: 24, Cols: 100}))
	tt := &testTerminal{tty: tty, drained: make(chan struct{})}
	go func() {
		defer close(tt.drained)
		buf := make([]byte, 4096)
		for {
			n, err := terminal.Read(buf)
			tt.mu.Lock()
			tt.output.Write(buf[:n])
			tt.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = tty.Close()
		<-tt.drained
		_ = terminal.Close()
	})
	stdin := os.Stdin
	os.Stdin = tty
	t.Cleanup(func() { os.Stdin = stdin })
	t.Setenv("TERM", "xterm-256color")
	return tt
}

// closedOutput closes the program side of the terminal and returns everything
// written to it.
func (tt *testTerminal) closedOutput() string {
	_ = tt.tty.Close()
	<-tt.drained
	tt.mu.Lock()
	defer tt.mu.Unlock()
	return tt.output.String()
}

func TestRunRejectsInvalidLimitBeforeTerminalCheck(t *testing.T) {
	limit := -1

	err := Run(t.Context(), Options{Stdout: io.Discard, Limit: &limit})

	require.EqualError(t, err, "tui limit must be non-negative")
	assert.NotErrorIs(t, err, errNotATTY)
}

func TestRunReturnsBootFailureWithoutDrawing(t *testing.T) {
	tt := openTestTerminal(t)
	bootErr := errors.New("daemon unreachable")
	old := bootDaemonConnectionForTUI
	bootDaemonConnectionForTUI = func(context.Context, Options) (daemonConnection, error) {
		return daemonConnection{}, bootErr
	}
	t.Cleanup(func() { bootDaemonConnectionForTUI = old })

	err := Run(t.Context(), Options{Stdout: tt.tty, Workspace: t.TempDir()})

	require.ErrorIs(t, err, bootErr)
	require.EqualError(t, err, "daemon unreachable")
	assert.Empty(t, tt.closedOutput(), "a failed boot must not start the program")
}

func TestRunCancelRestoresTerminalAndReportsSession(t *testing.T) {
	tt := openTestTerminal(t)
	release := make(chan struct{})
	close(release)
	recorder := &recordingTelemetry{
		opened: make(chan struct{}), ended: make(chan map[string]any, 1),
		release: release, finished: make(chan struct{}),
	}
	env := testenv.New(t, func(cfg *daemon.ServerConfig) { cfg.Telemetry = recorder })
	t.Setenv("KATA_SERVER", env.URL)
	t.Setenv("KATA_AUTH_TOKEN", "")
	guard, stopGuard := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(stopGuard)
	ctx, cancel := context.WithCancel(guard)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Stdout: tt.tty, SkipQuitConfirm: true, Workspace: t.TempDir()})
	}()
	select {
	case <-recorder.opened:
	case <-guard.Done():
		t.Fatal("TUI did not report app_opened")
	}

	cancel()

	var err error
	select {
	case err = <-done:
	case <-guard.Done():
		t.Fatal("Run did not return after its context was cancelled")
	}
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-recorder.ended:
	case <-guard.Done():
		t.Fatal("cancelled TUI did not report session_ended")
	}
	output := tt.closedOutput()
	enter := strings.LastIndex(output, "\x1b[?1049h")
	require.GreaterOrEqual(t, enter, 0, "the TUI never entered the alternate screen")
	assert.Contains(t, output[enter:], "\x1b[?1049l", "Run returned without leaving the alternate screen")
}
