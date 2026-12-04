//go:build !windows

package hooks

import (
	"testing"
	"time"
)

// TestRunner_KillTree_OrphanedChildrenDieToo pins that timeout cleanup
// escalates to SIGKILL on the entire process group. The hook's parent
// (hookprobe spawn-orphan) ignores SIGTERM AND outlives the hook
// timeout, so the runner cannot fall back to "process exited normally"
// — the only way the run can finish is for the SIGTERM/grace/SIGKILL
// path to take down the whole group. The test asserts a timed_out
// result and that the run completes well before the 30s child sleep
// expires.
func TestRunner_KillTree_OrphanedChildrenDieToo(t *testing.T) {
	rs := newRunnerSetup(t)
	rs.deps.GraceWindow = 100 * time.Millisecond
	cmdPath := hookprobePath(t)
	hook := ResolvedHook{
		Index:      11,
		Command:    cmdPath,
		Args:       []string{"spawn-orphan", "30s"},
		Timeout:    100 * time.Millisecond, //nolint:kennlint // deadlinetest: the helper leaves a child running; timeout must terminate the process group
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
	// Bound: full kill sequence (SIGTERM + 100ms grace + SIGKILL +
	// reap) must finish well before the 30s child sleep. If the group
	// SIGKILL regressed, this would block until the 30s child exits.
	var got runRecord
	select {
	case got = <-doneRun:
	case <-time.After(5 * time.Second):
		t.Fatalf("runJob did not finish within 5s, suggests orphan not killed (rs log: %s)", rs.logBuf.String())
	}
	if got.Result != "timed_out" {
		t.Fatalf("result = %q, want timed_out (rs log: %s)", got.Result, rs.logBuf.String())
	}
}
