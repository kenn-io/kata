package clitest

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.kenn.io/kata/internal/testfix"
)

// AsyncCLI wraps a long-running cobra command executing in a background
// goroutine. Use AwaitOutput to poll the captured stdout/stderr for expected
// substrings and stop to cancel the derived context and wait for completion.
type AsyncCLI struct {
	buf    *testfix.SyncBuffer
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// StartAsyncCLI builds a fresh root command with args, attaches a buffer to
// stdout/stderr, and runs Execute in a background goroutine under a context
// derived from ctx. ResetFlags is applied. Callers stop it via stop().
//
//nolint:revive // test helper: t *testing.T conventionally precedes ctx.
func StartAsyncCLI(t *testing.T, ctx context.Context, args ...string) *AsyncCLI {
	t.Helper()
	ResetFlags(t)
	derived, cancel := context.WithCancel(ctx)
	cmd := NewRootCmd()
	buf := &testfix.SyncBuffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	cmd.SetContext(derived)
	a := &AsyncCLI{buf: buf, cancel: cancel}
	a.wg.Go(func() {
		_ = cmd.Execute()
	})
	return a
}

// AwaitOutput polls the snapshot until predicate returns true or timeout
// expires. Returns the final snapshot in either case so callers can assert on
// the captured output.
func (a *AsyncCLI) AwaitOutput(predicate func(string) bool, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate(a.buf.String()) {
			break
		}
		//nolint:kennlint // sleeptest: The command writes to a buffer and sends no signal.
		time.Sleep(50 * time.Millisecond)
	}
	return a.buf.String()
}

// Stop cancels the derived context and waits for Execute to return.
func (a *AsyncCLI) Stop() {
	a.cancel()
	a.wg.Wait()
}
