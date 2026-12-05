//go:build !windows

package hooks

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRunner_KillTree_OrphanedChildrenDieToo pins that timeout cleanup
// escalates to SIGKILL on the entire process group. The hook's parent
// (hookprobe spawn-orphan) spawns a SIGTERM-ignoring child that connects back
// on a loopback socket, reports its PID, and holds that connection open for
// 30s. Because runJob redirects stdout/stderr to files rather than pipes, the
// test explicitly checks that the child's connection reaches EOF (proving the
// child died) after runJob returns timed_out within the bounded wait.
func TestRunner_KillTree_OrphanedChildrenDieToo(t *testing.T) {
	rs := newRunnerSetup(t)
	rs.deps.GraceWindow = 100 * time.Millisecond
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ready socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	tcpLn := ln.(*net.TCPListener)

	cmdPath := hookprobePath(t)
	hook := ResolvedHook{
		Index:      11,
		Command:    cmdPath,
		Args:       []string{"spawn-orphan", "30s", ln.Addr().String()},
		Timeout:    time.Second,
		WorkingDir: rs.dir,
	}
	job := HookJob{
		Event:      sampleEvent("issue.created"),
		Hook:       hook,
		EnqueuedAt: rs.deps.Now(),
	}
	doneRun := make(chan runRecord, 1)
	go func() {
		var rec runRecord
		deps := rs.deps
		deps.AppendRun = func(r runRecord) { rec = r }
		runJob(t.Context(), make(chan struct{}), job, deps)
		doneRun <- rec
	}()

	// Wait for the spawned child to install SIGTERM ignore and report its PID.
	if err := tcpLn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set ready listener deadline: %v", err)
	}
	conn, err := tcpLn.Accept()
	if err != nil {
		t.Fatalf("orphaned child did not signal readiness: %v (rs log: %s)", err, rs.logBuf.String())
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set ready read deadline: %v", err)
	}
	reader := bufio.NewReader(conn)
	pidLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read orphaned child PID: %v (rs log: %s)", err, rs.logBuf.String())
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(pidLine))
	if err != nil || childPID <= 0 || childPID == os.Getpid() {
		t.Fatalf("invalid orphaned child PID %q (err=%v)", pidLine, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	// Bound: full kill sequence (1s timeout + 100ms grace + SIGKILL +
	// reap) must finish well before the 30s child sleep.
	var got runRecord
	select {
	case got = <-doneRun:
	case <-time.After(5 * time.Second):
		t.Fatalf("runJob did not finish within 5s, suggests hook process not killed (rs log: %s)", rs.logBuf.String())
	}
	if got.Result != "timed_out" {
		t.Fatalf("result = %q, want timed_out (rs log: %s)", got.Result, rs.logBuf.String())
	}

	// The child holds conn open for 30s unless terminated by the group SIGKILL.
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set exit read deadline: %v", err)
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("orphaned child (pid %d) survived timeout cleanup: conn read err = %v", childPID, err)
	}
}
