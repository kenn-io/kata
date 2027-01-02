package hooks

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
)

const dispatcherTestGraceWindow = 500 * time.Millisecond
const dispatcherTestRunWait = 15 * time.Second

// mustNewDispatcher builds a Dispatcher rooted at a fresh temp KataHome with
// no-op resolvers and returns the dispatcher, a buffer capturing the daemon
// log, and the absolute path to the runs.jsonl appender for that DB.
func mustNewDispatcher(t *testing.T, hooks []ResolvedHook, cfg Config) (*Dispatcher, *strings.Builder, string) {
	t.Helper()
	root := t.TempDir()
	const dbHash = "testdbhash01"
	logBuf := &strings.Builder{}
	deps := DispatcherDeps{
		DBHash:          dbHash,
		KataHome:        root,
		DaemonLog:       log.New(logBuf, "", 0),
		AliasResolver:   func(_ context.Context, _ db.Event) (AliasSnapshot, bool, error) { return AliasSnapshot{}, false, nil },
		IssueResolver:   func(_ context.Context, _ db.Event) (IssueSnapshot, error) { return IssueSnapshot{}, nil },
		CommentResolver: func(_ context.Context, _ int64) (CommentSnapshot, error) { return CommentSnapshot{}, nil },
		ProjectResolver: func(_ context.Context, _ int64) (ProjectSnapshot, error) { return ProjectSnapshot{}, nil },
		Now:             time.Now,
		GraceWindow:     dispatcherTestGraceWindow,
	}
	loaded := LoadedConfig{Snapshot: Snapshot{Hooks: hooks}, Config: cfg}
	d, err := New(loaded, deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { cleanupDispatcher(t, d) })
	return d, logBuf, filepath.Join(root, "hooks", dbHash, "runs.jsonl")
}

// cleanupDispatcher first allows a graceful drain, then waits for the forced
// cancellation path to finish before TempDir cleanup removes runs.jsonl. The
// second wait matters on Windows, where an open appender prevents unlinking.
func cleanupDispatcher(t *testing.T, d *Dispatcher) {
	t.Helper()
	// Shutdown aborts in-flight work at deadline-2x GraceWindow, so a 2s
	// budget is too tight for five sequential process spawns on Windows CI.
	const budget = 20 * dispatcherTestGraceWindow
	// Runs from t.Cleanup, after t.Context() is canceled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), budget)
	err := d.Shutdown(ctx)
	cancel()
	if err == nil {
		return
	}
	waitCtx, waitCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
	defer waitCancel()
	require.NoError(t, d.Shutdown(waitCtx))
}

func TestDispatcher_New_DefersPrunerSeedUntilExplicitCall(t *testing.T) {
	root := t.TempDir()
	const dbHash = "deferseed01"
	outputDir := filepath.Join(root, "hooks", dbHash, "output")
	require.NoError(t, os.MkdirAll(outputDir, 0o700))
	mustWrite(t, filepath.Join(outputDir, "1.0.out"), 120)
	mustWrite(t, filepath.Join(outputDir, "2.0.out"), 180)

	deps := DispatcherDeps{
		DBHash:      dbHash,
		KataHome:    root,
		DaemonLog:   log.New(&strings.Builder{}, "", 0),
		Now:         time.Now,
		GraceWindow: dispatcherTestGraceWindow,
	}
	d, err := New(LoadedConfig{Config: defaultConfig()}, deps)
	require.NoError(t, err)
	t.Cleanup(func() { cleanupDispatcher(t, d) })

	require.Zero(t, d.pruner.Total(), "New must not walk outputDir before SeedPruner is called")

	d.SeedPruner(t.Context())
	require.Equal(t, int64(300), d.pruner.Total(), "SeedPruner must total pre-existing output files")
}

func TestDispatcher_SeedPruner_RetriesAfterCanceledWalk(t *testing.T) {
	root := t.TempDir()
	const dbHash = "retryseed01"
	outputDir := filepath.Join(root, "hooks", dbHash, "output")
	require.NoError(t, os.MkdirAll(outputDir, 0o700))
	mustWrite(t, filepath.Join(outputDir, "1.0.out"), 120)
	mustWrite(t, filepath.Join(outputDir, "2.0.out"), 180)

	deps := DispatcherDeps{
		DBHash:      dbHash,
		KataHome:    root,
		DaemonLog:   log.New(&strings.Builder{}, "", 0),
		Now:         time.Now,
		GraceWindow: dispatcherTestGraceWindow,
	}
	d, err := New(LoadedConfig{Config: defaultConfig()}, deps)
	require.NoError(t, err)
	t.Cleanup(func() { cleanupDispatcher(t, d) })

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	d.SeedPruner(canceledCtx)
	require.Zero(t, d.pruner.Total(), "canceled SeedPruner must not mark seeding complete")

	d.SeedPruner(t.Context())
	require.Equal(t, int64(300), d.pruner.Total(), "subsequent SeedPruner call must retry and total pre-existing files")
}

func TestDispatcher_SeedPruner_BlockedAppendDoesNotDoubleCount(t *testing.T) {
	root := t.TempDir()
	const dbHash = "blockappend01"
	outputDir := filepath.Join(root, "hooks", dbHash, "output")
	require.NoError(t, os.MkdirAll(outputDir, 0o700))
	mustWrite(t, filepath.Join(outputDir, "10.0.out"), 50)
	mustWrite(t, filepath.Join(outputDir, "20.0.out"), 80)

	cfg := defaultConfig()
	cfg.OutputDiskCap = 150
	deps := DispatcherDeps{
		DBHash:      dbHash,
		KataHome:    root,
		DaemonLog:   log.New(&strings.Builder{}, "", 0),
		Now:         time.Now,
		GraceWindow: dispatcherTestGraceWindow,
	}
	d, err := New(LoadedConfig{Config: cfg}, deps)
	require.NoError(t, err)
	t.Cleanup(func() { cleanupDispatcher(t, d) })

	// Mark group 20.0 active and pause inside runsAppender.Append so
	// SeedPruner runs to completion after AppendRun reaches runs.jsonl
	// recording and before AddRun executes.
	key := groupKey{eventID: 20, hookIndex: 0}
	d.active.Store(key, struct{}{})
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAppend := func() { releaseOnce.Do(func() { close(release) }) }
	d.appender.onAppend = func() {
		close(entered)
		<-release
	}
	appendDone := make(chan struct{})
	t.Cleanup(func() {
		releaseAppend()
		<-appendDone
	})
	go func() {
		defer close(appendDone)
		d.runDeps().AppendRun(runRecord{
			EventID:     20,
			HookIndex:   0,
			StdoutBytes: 80,
		})
	}()
	<-entered

	d.SeedPruner(t.Context())
	require.Equal(t, int64(50), d.pruner.Total(), "SeedPruner must skip active group 20.0 while Append blocks")

	releaseAppend()
	<-appendDone

	// 50 + 80 = 130 <= 150: both files must remain and total must match disk.
	assertRetained(t, filepath.Join(outputDir, "10.0.out"))
	assertRetained(t, filepath.Join(outputDir, "20.0.out"))
	require.Equal(t, int64(130), d.pruner.Total())
	require.False(t, d.isGroupActive(key), "active marker must be cleared after AppendRun finishes")
}

// newTestHook builds a ResolvedHook that runs the hookprobe binary with the
// given args and the production event matcher.
func newTestHook(t *testing.T, event string, args ...string) ResolvedHook {
	t.Helper()
	canonical, match, err := compileEventMatcher(event)
	if err != nil {
		t.Fatalf("compile event matcher %q: %v", event, err)
	}
	return ResolvedHook{
		Index:      0,
		Event:      canonical,
		Match:      match,
		Command:    hookprobePath(t),
		Args:       args,
		Timeout:    2 * time.Second,
		WorkingDir: t.TempDir(),
	}
}

// enqueueEvents pushes count events of the given type into d, with sequential
// IDs starting at startID and ProjectID/ProjectName placeholders.
func enqueueEvents(d *Dispatcher, eventType string, startID, count int) {
	for i := range count {
		d.Enqueue(db.Event{
			ID:          int64(startID + i),
			Type:        eventType,
			ProjectID:   1,
			ProjectName: "x",
		})
	}
}

func TestDispatcher_Enqueue_RoutesToMatchingHooks(t *testing.T) {
	hookA := newTestHook(t, "issue.created", "exit", "0")
	hookB := newTestHook(t, "issue.updated", "exit", "0")
	hookB.Index = 1
	cfg := defaultConfig()
	cfg.PoolSize = 2
	cfg.QueueCap = 8
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{hookA, hookB}, cfg)
	enqueueEvents(d, "issue.created", 100, 1)
	if !waitForLines(t, runsPath, 1, dispatcherTestRunWait) {
		t.Fatal("expected 1 run for hookA")
	}
	enqueueEvents(d, "issue.updated", 101, 1)
	if !waitForLines(t, runsPath, 2, dispatcherTestRunWait) {
		t.Fatal("expected 2 runs after second event")
	}
}

func TestDispatcherEnqueueLeasesEachAcceptedHookJob(t *testing.T) {
	hookA := newTestHook(t, "*", "exit", "0")
	hookB := newTestHook(t, "*", "exit", "0")
	hookB.Index = 1
	cfg := defaultConfig()
	cfg.PoolSize = 2
	cfg.QueueCap = 4
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{hookA, hookB}, cfg)
	var acquired atomic.Int32
	var released atomic.Int32
	d.deps.AcquireDrain = func() (*ActivityLease, bool) {
		acquired.Add(1)
		return activity.NewLease(func() { released.Add(1) }, nil), true
	}

	d.Enqueue(db.Event{ID: 1, Type: "issue.created", ProjectID: 1, ProjectName: "x"})
	require.True(t, waitForLines(t, runsPath, 2, 5*time.Second))
	cleanupDispatcher(t, d)
	require.Equal(t, int32(2), acquired.Load())
	require.Equal(t, int32(2), released.Load())
}

func TestDispatcherEnqueueFromUsesAdmittedParentFork(t *testing.T) {
	hook := newTestHook(t, "*", "exit", "0")
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 1
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{hook}, cfg)
	d.deps.AcquireDrain = func() (*ActivityLease, bool) { return nil, false }
	var released atomic.Int32

	EnqueueFrom(d, db.Event{ID: 1, Type: "issue.created", ProjectID: 1}, func() (*ActivityLease, bool) {
		return activity.NewLease(func() { released.Add(1) }, nil), true
	})

	require.True(t, waitForLines(t, runsPath, 1, 5*time.Second))
	cleanupDispatcher(t, d)
	require.Equal(t, int32(1), released.Load())
}

func TestDispatcherAttemptsAdmissionForEachMatchingHook(t *testing.T) {
	hookA := newTestHook(t, "*", "exit", "0")
	hookB := newTestHook(t, "*", "exit", "0")
	hookB.Index = 1
	cfg := defaultConfig()
	d, logBuf, runsPath := mustNewDispatcher(t, []ResolvedHook{hookA, hookB}, cfg)
	var attempts atomic.Int32
	d.deps.AcquireDrain = func() (*ActivityLease, bool) {
		attempts.Add(1)
		return nil, false
	}

	d.Enqueue(db.Event{ID: 1, Type: "issue.created", ProjectID: 1})
	require.Equal(t, int32(2), attempts.Load())
	require.Zero(t, countJSONLLines(runsPath))
	require.Equal(t, int64(2), d.dropped.Load(), "denied admission must count as a dropped job")
	require.Contains(t, logBuf.String(), "hook_admission_denied")
}

func TestDispatcherReleasesActivityWhenHookExecutionPanics(t *testing.T) {
	hook := newTestHook(t, "*", "exit", "0")
	cfg := defaultConfig()
	d, _, _ := mustNewDispatcher(t, []ResolvedHook{hook}, cfg)
	rd := d.runDeps()
	rd.Alias = func(context.Context, db.Event) (AliasSnapshot, bool, error) {
		panic("resolver panic")
	}
	var released atomic.Int32

	d.runOne(rd, queuedHookJob{
		Event: db.Event{ID: 1, Type: "issue.created"}, Hook: hook,
		lease: activity.NewLease(func() { released.Add(1) }, nil),
	})

	require.Equal(t, int32(1), released.Load())
}

func TestDispatcher_Enqueue_RoutesProjectAndRecurrenceExactAndWildcardHooks(t *testing.T) {
	projectHook := newTestHook(t, "project.created", "exit", "0")
	recurrenceHook := newTestHook(t, "recurrence.created", "exit", "0")
	recurrenceHook.Index = 1
	wildcardHook := newTestHook(t, "*", "exit", "0")
	wildcardHook.Index = 2
	cfg := defaultConfig()
	cfg.PoolSize = 3
	cfg.QueueCap = 8
	dispatcher, _, runsPath := mustNewDispatcher(t,
		[]ResolvedHook{projectHook, recurrenceHook, wildcardHook}, cfg)

	enqueueEvents(dispatcher, "project.created", 300, 1)
	if !waitForLines(t, runsPath, 2, 5*time.Second) {
		t.Fatal("expected exact and wildcard project hooks")
	}
	enqueueEvents(dispatcher, "recurrence.created", 301, 1)
	if !waitForLines(t, runsPath, 4, 5*time.Second) {
		t.Fatal("expected exact and wildcard recurrence hooks")
	}
}

func TestDispatcher_Enqueue_QueueFullDropsAndCounts(t *testing.T) {
	slow := newTestHook(t, "*", "sleep", "200ms")
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 1
	cfg.QueueFullLogInterval = 10 * time.Millisecond
	d, _, _ := mustNewDispatcher(t, []ResolvedHook{slow}, cfg)
	var acquired atomic.Int32
	var released atomic.Int32
	d.deps.AcquireDrain = func() (*ActivityLease, bool) {
		acquired.Add(1)
		return activity.NewLease(func() { released.Add(1) }, nil), true
	}
	enqueueEvents(d, "issue.created", 200, 10)
	// At least N-2 should drop (1 in queue + 1 in flight + N-2 dropped).
	if got := d.dropped.Load(); got < 5 {
		t.Fatalf("dropped=%d, want >=5", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, d.Shutdown(ctx))
	require.Equal(t, acquired.Load(), released.Load(), "every accepted or dropped job must release its lease")
}

func TestDispatcher_Enqueue_AfterShutdown_NoOp(t *testing.T) {
	cfg := defaultConfig()
	d, _, _ := mustNewDispatcher(t, nil, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	d.Enqueue(db.Event{ID: 1, Type: "issue.created"}) // must not panic
}

func TestDispatcher_Shutdown_Idempotent(t *testing.T) {
	cfg := defaultConfig()
	d, _, _ := mustNewDispatcher(t, nil, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown should return nil, got %v", err)
	}
}

func TestDispatcher_Shutdown_Timeout_ReportsInflight(t *testing.T) {
	stuck := newTestHook(t, "*", "term-ignore", "10s")
	stuck.Timeout = 5 * time.Second
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 4
	d, logBuf, _ := mustNewDispatcher(t, []ResolvedHook{stuck}, cfg)
	enqueueEvents(d, "issue.created", 300, 1)
	waitForInflight(t, d, 1, 5*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the term-ignore hook keeps Shutdown waiting until it fires
	defer cancel()
	if err := d.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown with 5ms ctx vs term-ignore should return error")
	}
	if !strings.Contains(logBuf.String(), "timed out") {
		t.Fatalf("daemon log missing 'timed out': %q", logBuf.String())
	}
}

func TestDispatcher_Shutdown_DrainsQueued(t *testing.T) {
	hold := newTestHook(t, "*", "sleep", "20ms")
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 5
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{hold}, cfg)
	var acquired atomic.Int32
	var released atomic.Int32
	d.deps.AcquireDrain = func() (*ActivityLease, bool) {
		acquired.Add(1)
		return activity.NewLease(func() { released.Add(1) }, nil), true
	}
	enqueueEvents(d, "issue.created", 400, 5)
	// Exercise graceful draining without a deadline that can force queued jobs
	// to be dropped on slow runners. Deadline cancellation is tested separately.
	if err := d.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	lines := countJSONLLines(runsPath)
	require.Equal(t, 5, lines, "graceful shutdown must drain every accepted hook")
	require.Equal(t, acquired.Load(), released.Load(), "shutdown must release in-flight and queued leases")
}

func TestDispatcher_Shutdown_CancelsInFlightBeforeDeadlineAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := defaultConfig()
		cfg.PoolSize = 0
		d, _, _ := mustNewDispatcher(t, nil, cfg)
		var cancelledAt time.Time
		joined := false
		// Model a worker that needs the entire grace window after cancellation.
		d.wg.Go(func() {
			<-d.done
			cancelledAt = time.Now()
			time.Sleep(dispatcherTestGraceWindow)
			joined = true
		})
		const budget = 5 * dispatcherTestGraceWindow
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()

		require.NoError(t, d.Shutdown(ctx))
		require.True(t, joined, "Shutdown must join the worker")
		require.Equal(t, start.Add(budget-2*dispatcherTestGraceWindow), cancelledAt)
		require.Equal(t, start.Add(budget-dispatcherTestGraceWindow), time.Now())
		require.NoError(t, ctx.Err(), "worker must join before the deadline")
	})
}

func TestDispatcher_Shutdown_CancelsRealProcessAndJoins(t *testing.T) {
	slow := newTestHook(t, "*", "sleep", "10s")
	slow.Timeout = 10 * time.Second
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 4
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{slow}, cfg)
	enqueueEvents(d, "issue.created", 500, 1)
	waitForInflight(t, d, 1, 5*time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, d.Shutdown(ctx), context.Canceled)

	// Process creation and reaping use real time; the deadline contract is tested above.
	require.NoError(t, d.Shutdown(t.Context()))
	data, readErr := os.ReadFile(runsPath) //nolint:gosec // G304: test-controlled path under t.TempDir()
	require.NoError(t, readErr)
	require.Contains(t, string(data), `"result":"daemon_shutdown"`)
}

func TestDispatcher_ProducerDrainAcceptsHandoffsAfterIdleAdmissionCloses(t *testing.T) {
	hook := newTestHook(t, "*", "exit", "0")
	cfg := defaultConfig()
	d, _, runsPath := mustNewDispatcher(t, []ResolvedHook{hook}, cfg)
	d.deps.AcquireDrain = func() (*ActivityLease, bool) { return nil, false }

	d.Enqueue(db.Event{ID: 1, Type: "issue.created"})
	d.BeginProducerDrain()
	d.Enqueue(db.Event{ID: 2, Type: "issue.created"})
	d.EnqueueFrom(db.Event{ID: 3, Type: "issue.created"}, func() (*ActivityLease, bool) {
		return nil, false
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, d.Shutdown(ctx))
	require.Equal(t, 2, countJSONLLines(runsPath))
}

func TestDispatcher_Reload_AtomicWithEnqueue(t *testing.T) {
	first := newTestHook(t, "*", "exit", "0")
	cfg := defaultConfig()
	d, _, _ := mustNewDispatcher(t, []ResolvedHook{first}, cfg)
	for i := range 50 {
		newHook := newTestHook(t, "issue.created", "exit", "0")
		var wg sync.WaitGroup
		wg.Go(func() { enqueueEvents(d, "issue.created", i*4, 4) })
		d.Reload(LoadedConfig{Snapshot: Snapshot{Hooks: []ResolvedHook{newHook}}, Config: cfg})
		wg.Wait()
	}
}

func TestDispatcher_AliasResolverContext_CancelsOnShutdown(t *testing.T) {
	h := newTestHook(t, "*", "sleep", "5s")
	h.Timeout = 30 * time.Second
	cfg := defaultConfig()
	cfg.PoolSize = 1
	cfg.QueueCap = 1

	// Capture the ctx the resolver was given.
	captured := make(chan context.Context, 1)
	deps := DispatcherDeps{
		DBHash:    "testdbhash01",
		KataHome:  t.TempDir(),
		DaemonLog: log.New(&strings.Builder{}, "", 0),
		AliasResolver: func(ctx context.Context, _ db.Event) (AliasSnapshot, bool, error) {
			select {
			case captured <- ctx:
			default:
			}
			return AliasSnapshot{}, false, nil
		},
		IssueResolver:   func(_ context.Context, _ db.Event) (IssueSnapshot, error) { return IssueSnapshot{}, nil },
		CommentResolver: func(_ context.Context, _ int64) (CommentSnapshot, error) { return CommentSnapshot{}, nil },
		ProjectResolver: func(_ context.Context, _ int64) (ProjectSnapshot, error) { return ProjectSnapshot{}, nil },
		Now:             time.Now,
		GraceWindow:     50 * time.Millisecond,
	}
	loaded := LoadedConfig{Snapshot: Snapshot{Hooks: []ResolvedHook{h}}, Config: cfg}
	d, err := New(loaded, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupDispatcher(t, d) })

	enqueueEvents(d, "issue.created", 500, 1)
	var got context.Context
	select {
	case got = <-captured:
	case <-time.After(2 * time.Second):
		t.Fatal("alias resolver was never invoked")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_ = d.Shutdown(ctx)
	select {
	case <-got.Done():
	case <-time.After(time.Second):
		t.Fatal("alias resolver context did not cancel after Shutdown")
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer waitCancel()
	require.NoError(t, d.Shutdown(waitCtx))
}

func waitForLines(t *testing.T, path string, n int, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if countJSONLLines(path) >= n {
			return true
		}
		time.Sleep(10 * time.Millisecond) //nolint:kennlint // sleeptest: hooks are real processes; the runs file is the output under test and sends no signal
	}
	return false
}

func waitForInflight(t *testing.T, d *Dispatcher, n int32, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if d.inflight.Load() >= n {
			return
		}
		time.Sleep(10 * time.Millisecond) //nolint:kennlint // sleeptest: hooks are real processes; the dispatcher only counts them and sends no signal
	}
	t.Fatalf("timed out waiting for %d in-flight hook run(s); got %d", n, d.inflight.Load())
}

// countJSONLLines returns the number of non-empty lines in path. A
// missing file or empty file both count as 0; the appender creates an
// empty runs.jsonl at startup, so naive `Count("\n")+1` would falsely
// report 1 line on every empty file.
func countJSONLLines(path string) int {
	data, err := os.ReadFile(path) //nolint:gosec // G304: test-controlled path under t.TempDir()
	if err != nil {
		return 0
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}
