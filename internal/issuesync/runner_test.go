package issuesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

type testAdapter struct {
	prepare func(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error)
}

type stalledScheduleStore struct{ db.Storage }

type staggeredScheduleStore struct {
	*stalledScheduleStore
	scans atomic.Int32
}

func (s *staggeredScheduleStore) ListDueIssueSyncBindings(context.Context, string, time.Time, time.Time, int) ([]db.IssueSyncBinding, error) {
	bindings := []db.IssueSyncBinding{{ID: 1, ProjectID: 1}, {ID: 2, ProjectID: 1}}
	if s.scans.Add(1) == 1 {
		return bindings[:1], nil
	}
	return bindings, nil
}

func (*stalledScheduleStore) ListDueIssueSyncBindings(context.Context, string, time.Time, time.Time, int) ([]db.IssueSyncBinding, error) {
	return []db.IssueSyncBinding{{ID: 1, ProjectID: 1, Provider: "synthetic", SourceKey: "synthetic:first"}, {ID: 2, ProjectID: 1, Provider: "synthetic", SourceKey: "synthetic:second"}}, nil
}
func (*stalledScheduleStore) ClaimIssueSyncBinding(_ context.Context, id int64, provider string, _, _ time.Time) (db.IssueSyncBinding, bool, error) {
	return db.IssueSyncBinding{ID: id, ProjectID: 1, Provider: provider}, true, nil
}
func (*stalledScheduleStore) RecordIssueSyncError(context.Context, db.IssueSyncErrorParams) (db.IssueSyncStatus, error) {
	return db.IssueSyncStatus{}, nil
}

func scheduledRunner(prepare func(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error)) *Runner {
	return NewRunner(RunnerConfig{Store: &stalledScheduleStore{}, Adapter: &testAdapter{prepare: prepare}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func TestScheduledStalledSourceHasBoundedDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var second atomic.Bool
		r := scheduledRunner(func(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			if b.ID == 1 {
				<-ctx.Done()
				return Prepared{}, ctx.Err()
			}
			second.Store(true)
			return Prepared{}, errors.New("synthetic failure")
		})
		waitForScheduledWork(t, r.runDue)
		require.True(t, second.Load(), "a stalled source prevented the next source from starting")
	})
}

func TestScheduledLaterDueSourceRunsWhileSiblingStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var second atomic.Bool
		var firstStarts atomic.Int32
		r := scheduledRunner(func(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			if b.ID == 1 {
				firstStarts.Add(1)
				<-ctx.Done()
				return Prepared{}, ctx.Err()
			}
			return Prepared{}, errors.New("synthetic failure")
		})
		r.config.Store = &staggeredScheduleStore{stalledScheduleStore: &stalledScheduleStore{}}
		r.config.Progress = NewProgressTracker()
		r.config.Progress.OnResult = func(_ string, id int64, _ error) {
			if id == 2 {
				second.Store(true)
			}
		}
		r.config.Interval = time.Minute
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		got := second.Load()
		cancel()
		<-done
		require.True(t, got, "later-due sibling must finish before stalled source is released")
		require.Equal(t, int32(1), firstStarts.Load(), "a running source must not be admitted twice")
	})
}

type fairScheduleStore struct {
	*stalledScheduleStore
	scans atomic.Int32
}

func (s *fairScheduleStore) ListDueIssueSyncBindings(context.Context, string, time.Time, time.Time, int) ([]db.IssueSyncBinding, error) {
	if s.scans.Add(1) == 1 {
		return []db.IssueSyncBinding{{ID: 1, ProjectID: 1}}, nil
	}
	return []db.IssueSyncBinding{{ID: 3, ProjectID: 2}, {ID: 2, ProjectID: 1}}, nil
}

func TestScheduledOlderProjectIsNotBypassed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sibling, other atomic.Bool
		reopen := make(chan struct{})
		r := scheduledRunner(func(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			switch b.ID {
			case 1:
				<-ctx.Done()
			case 2:
				sibling.Store(true)
			case 3:
				other.Store(true)
			}
			return Prepared{}, errors.New("synthetic failure")
		})
		r.config.Store = &fairScheduleStore{stalledScheduleStore: &stalledScheduleStore{}}
		r.config.Interval = time.Minute
		r.config.DrainAdmission = denyFifthAdmission(reopen)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		bFirst, aWaiting := other.Load(), !sibling.Load()
		close(reopen)
		synctest.Wait()
		aProgress := sibling.Load()
		cancel()
		<-done
		require.True(t, bFirst, "older B1 must be admitted while A1 is stalled")
		require.True(t, aWaiting, "A2 must not be admitted before B1")
		require.True(t, aProgress, "A2 must progress while A1 remains stalled")
	})
}

// Scan, A1, scan, B1, then deny A2 until explicitly reopened.
func denyFifthAdmission(reopen <-chan struct{}) activity.WaitableAdmission {
	var admissions atomic.Int32
	return func() (*activity.Lease, bool, <-chan struct{}) {
		if admissions.Add(1) == 5 {
			return nil, false, reopen
		}
		return activity.NewLease(func() {}, nil), true, nil
	}
}

func TestScheduledCanceledContextDoesNotAdmitWork(t *testing.T) {
	var admitted atomic.Int32
	r := scheduledRunner(func(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error) {
		return Prepared{}, errors.New("unexpected work")
	})
	r.config.Interval = time.Minute
	r.config.DrainAdmission = func() (*activity.Lease, bool, <-chan struct{}) {
		admitted.Add(1)
		return activity.NewLease(func() {}, nil), true, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, r.Run(ctx), context.Canceled)
	require.Zero(t, admitted.Load())
}

// Wait until all runnable work finishes, then cancel and join blocked workers.
func waitForScheduledWork(t *testing.T, run func(context.Context) (<-chan struct{}, bool, error)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { _, _, _ = run(ctx); close(done) }()
	synctest.Wait()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestScheduledSourceConcurrencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		r := scheduledRunner(func(ctx context.Context, _ db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			started.Add(1)
			<-ctx.Done()
			return Prepared{}, ctx.Err()
		})
		waitForScheduledWork(t, func(ctx context.Context) (<-chan struct{}, bool, error) {
			return r.runDueProject(ctx, []int64{1, 2, 3, 4, 5})
		})
		require.Equal(t, int32(4), started.Load())
	})
}

func TestScheduledSourceHasNoAddedDeadline(t *testing.T) {
	var deadline atomic.Bool
	r := scheduledRunner(func(ctx context.Context, _ db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		if _, ok := ctx.Deadline(); ok {
			deadline.Store(true)
		}
		return Prepared{}, errors.New("synthetic failure")
	})
	_, _, err := r.runDue(t.Context())
	require.ErrorContains(t, err, "synthetic failure")
	require.False(t, deadline.Load(), "scheduler must not add a deadline to an unbounded run")
}

func (*testAdapter) Provider() string     { return "synthetic" }
func (*testAdapter) InitialPhase() string { return "source" }
func (a *testAdapter) Prepare(ctx context.Context, b db.IssueSyncBinding, at time.Time) (Prepared, error) {
	return a.prepare(ctx, b, at)
}

type statusErrorTestAdapter struct {
	*testAdapter
	statusErr error
}

func (a *statusErrorTestAdapter) OpenStatus(context.Context, db.IssueSyncBinding, time.Time) (StatusRun, error) {
	return nil, a.statusErr
}

func testStore(t *testing.T) *sqlitestore.Store {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	s, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}
func testBinding(t *testing.T, s db.Storage, name, provider string) db.IssueSyncBinding {
	t.Helper()
	p, err := s.CreateProject(t.Context(), name)
	require.NoError(t, err)
	b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: provider, SourceKey: provider + ":" + name, RemoteID: name, DisplayName: name, Config: []byte(`{}`), IntervalSeconds: 300})
	require.NoError(t, err)
	return b
}
func testPrepared(b db.IssueSyncBinding, at time.Time) Prepared {
	return Prepared{Binding: b, Batch: db.ImportBatchParams{Actor: "sync", Items: []db.ImportItem{{ExternalID: "item-1", Title: "task", Author: "author", Status: "open", CreatedAt: at.Add(-time.Hour), UpdatedAt: at.Add(-time.Minute)}}}}
}
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runner")
		var zero T
		return zero
	}
}

// A missing provider filter imports the other provider; a missing stable source duplicates replay events.
func TestRunnerAdapterIsolationAndReplay(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "spoke-project", "synthetic")
	other := testBinding(t, s, "hub-project", "github")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	tracker := NewProgressTracker()
	events := 0
	a := &testAdapter{prepare: func(ctx context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		require.Equal(t, b.ID, binding.ID)
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return Prepared{}, ctx.Err()
		}
		return testPrepared(binding, at), nil
	}}
	r := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }, Progress: tracker, EventSink: func(_ context.Context, project int64, e []db.Event) error {
		require.Equal(t, b.ProjectID, project)
		events += len(e)
		return nil
	}})
	done := make(chan error, 1)
	go func() { done <- r.Run(t.Context()) }()
	receive(t, entered)
	require.Equal(t, "source", tracker.Snapshot(b.ID, at).Phase)
	_, err := r.RunOnce(t.Context(), b.ID)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	close(release)
	require.NoError(t, receive(t, done))
	status, err := syncfixture.SingleIssueSyncStatus(t.Context(), s, b.ProjectID)
	require.NoError(t, err)
	require.Equal(t, 1, status.LastCreated)
	untouched, err := syncfixture.SingleIssueSyncStatus(t.Context(), s, other.ProjectID)
	require.NoError(t, err)
	require.Nil(t, untouched.LastAttemptAt)
	eventsAfterFirst := events
	require.Positive(t, eventsAfterFirst)
	replay, err := r.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, replay.Import.Unchanged)
	require.Equal(t, eventsAfterFirst, events)
}

func TestRunnerOnceOnlyClassifiesStatusPassBlocksAsWarnings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentErr  error
		wantWarning bool
		wantCreated int
	}{
		{name: "blocked content read is fatal", contentErr: &StatusError{Message: "content read blocked", Blocked: true}},
		{name: "blocked status pass preserves successful content", wantWarning: true, wantCreated: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "example-project", "synthetic")
			b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: b.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300})
			require.NoError(t, err)
			at := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
			statusErr := &StatusError{Message: "status read blocked", Blocked: true}
			a := &statusErrorTestAdapter{
				testAdapter: &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
					if tc.contentErr != nil {
						return Prepared{}, tc.contentErr
					}
					return testPrepared(binding, at), nil
				}},
				statusErr: statusErr,
			}
			r := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }})

			result, err := r.RunOnce(t.Context(), b.ID)

			if tc.contentErr != nil {
				require.ErrorIs(t, err, tc.contentErr)
				require.ErrorContains(t, err, statusErr.Error())
			} else {
				require.ErrorIs(t, err, statusErr)
			}
			require.Equal(t, tc.wantWarning, IsBlockedStatusWarning(err))
			require.Equal(t, tc.wantCreated, result.Import.Created)
		})
	}
}

// Binding-local deadline failures must not terminate the parent worker or skip other due bindings.
func TestRunnerBindingDeadlineKeepsSchedulerAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &completedSuccessStore{Storage: testStore(t), completed: make(chan db.IssueSyncStatus, 4), failed: make(chan db.IssueSyncStatus, 4)}
		bad := testBinding(t, s, "spoke-project", "synthetic")
		good := testBinding(t, s, "hub-project", "synthetic")
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var ticks atomic.Int64
		goodCalls := make(chan struct{}, 4)
		var badCount, goodCount atomic.Int32
		badCalls := make(chan struct{}, 4)
		a := &testAdapter{prepare: func(ctx context.Context, b db.IssueSyncBinding, _ time.Time) (Prepared, error) {
			if b.ID == bad.ID {
				badCount.Add(1)
				badCalls <- struct{}{}
				<-ctx.Done()
				return Prepared{}, ctx.Err()
			}
			goodCount.Add(1)
			goodCalls <- struct{}{}
			return testPrepared(b, at), nil
		}}
		wake := make(chan struct{}, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at.Add(time.Duration(ticks.Load()) * time.Minute) }, RunTimeout: time.Second, Interval: time.Hour, Wake: wake, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		done := make(chan error, 1)
		stopped := make(chan struct{})
		go func() { defer close(stopped); done <- r.Run(ctx) }()
		defer func() { cancel(); <-stopped }()
		receive(t, goodCalls)
		receive(t, badCalls)
		committed := receive(t, s.completed)
		require.Equal(t, good.ProjectID, committed.ProjectID)
		require.Equal(t, good.ID, committed.BindingID)
		require.NotNil(t, committed.LastSuccessAt)
		failedStatus := receive(t, s.failed)
		require.Equal(t, bad.ID, failedStatus.BindingID)
		require.Equal(t, bad.ProjectID, failedStatus.ProjectID)
		require.Contains(t, failedStatus.LastError, "deadline exceeded")
		failed, err := s.IssueSyncBindingByID(t.Context(), bad.ID)
		require.NoError(t, err)
		require.Nil(t, failed.LastCursorAt)
		status, err := syncfixture.SingleIssueSyncStatus(t.Context(), s, bad.ProjectID)
		require.NoError(t, err)
		require.Contains(t, status.LastError, "deadline exceeded")
		select {
		case err := <-done:
			t.Fatalf("scheduler exited while parent live: %v", err)
		default:
		}
		synctest.Wait()
		ticks.Store(10)
		wake <- struct{}{}
		receive(t, goodCalls)
		receive(t, badCalls)
		cancel()
		require.ErrorIs(t, receive(t, done), context.Canceled)
		require.Equal(t, int32(2), goodCount.Load())
		require.Equal(t, int32(2), badCount.Load())
	})
}

func TestRunnerClaimFences(t *testing.T) {
	for _, mode := range []string{"disable-reenable", "stale-replacement", "finalizer-failure", "cancel-between-chunks", "import-failure", "stale-finalizer", "identity"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "spoke-project", "synthetic")
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			originalCursor := at.Add(-time.Hour)
			claim := originalCursor.Add(-time.Minute)
			_, ok, err := s.ClaimIssueSyncBinding(t.Context(), b.ID, "synthetic", claim, claim.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, ok)
			_, err = s.RecordIssueSyncSuccess(t.Context(), db.IssueSyncSuccessParams{BindingID: b.ID, StartedAt: claim, At: originalCursor, CursorAt: originalCursor})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			successor := at.Add(time.Hour)
			finalized := false
			a := &testAdapter{prepare: func(ctx context.Context, b db.IssueSyncBinding, started time.Time) (Prepared, error) {
				p := testPrepared(b, at)
				p.Batch.Items = append(p.Batch.Items, db.ImportItem{ExternalID: "item-2", Title: "second task", Author: "author", Status: "open", CreatedAt: at, UpdatedAt: at})
				p.Finalize = func(ctx context.Context) (db.IssueSyncBinding, error) {
					finalized = true
					if mode == "finalizer-failure" {
						return b, errors.New("finalizer failed")
					}
					return s.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{BindingID: b.ID, StartedAt: &started, BindingUpdatedAt: new(b.UpdatedAt), DisplayName: "old metadata", Config: []byte(`{}`)})
				}
				switch mode {
				case "disable-reenable":
					_, err := syncfixture.DisableSingleIssueSyncBinding(ctx, s, b.ProjectID)
					require.NoError(t, err)
					_, err = s.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: b.ProjectID, Provider: b.Provider, SourceKey: b.SourceKey, RemoteID: b.RemoteID, DisplayName: "new metadata", Config: []byte(`{}`), IntervalSeconds: 300})
					require.NoError(t, err)
				case "stale-replacement":
					_, ok, err := s.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, successor, at.Add(time.Minute))
					require.NoError(t, err)
					require.True(t, ok)
				case "identity":
					p.Binding.SourceKey = "synthetic:wrong"
				}
				return p, nil
			}}
			store := &failureStore{Storage: s}
			if mode == "import-failure" {
				store.failAt = 2
			}
			emitted := 0
			r := NewRunner(RunnerConfig{Store: store, Adapter: a, Clock: func() time.Time { return at }, InitialBatchSize: 1, EventSink: func(_ context.Context, _ int64, e []db.Event) error {
				emitted += len(e)
				if mode == "cancel-between-chunks" {
					cancel()
				}
				if mode == "stale-finalizer" && store.calls == 2 {
					_, ok, err := s.ClaimIssueSyncBinding(t.Context(), b.ID, b.Provider, successor, at.Add(time.Minute))
					require.NoError(t, err)
					require.True(t, ok)
				}
				return nil
			}})
			result, err := r.RunOnce(ctx, b.ID)
			require.Error(t, err)
			switch mode {
			case "disable-reenable":
				require.ErrorIs(t, err, db.ErrIssueSyncBindingChanged)
			case "stale-replacement", "stale-finalizer":
				require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
			}
			if mode == "cancel-between-chunks" {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, 1, result.Import.Created)
				require.Positive(t, emitted)
			}
			if mode == "finalizer-failure" || mode == "stale-finalizer" {
				require.True(t, finalized)
				require.Equal(t, 2, result.Import.Created)
			} else {
				require.False(t, finalized)
			}
			failedBinding, err := s.IssueSyncBindingByID(t.Context(), b.ID)
			require.NoError(t, err)
			require.Equal(t, &originalCursor, failedBinding.LastCursorAt)
			status, err := syncfixture.SingleIssueSyncStatus(t.Context(), s, b.ProjectID)
			require.NoError(t, err)
			if mode == "stale-replacement" || mode == "stale-finalizer" {
				require.NotNil(t, status.SyncStartedAt)
				require.Equal(t, successor, *status.SyncStartedAt)
				require.NotEqual(t, "old metadata", failedBinding.DisplayName)
			}
		})
	}
}

type failureStore struct {
	db.Storage
	calls, failAt int
	sizes         []int
}

func (s *failureStore) ImportBatch(ctx context.Context, p db.ImportBatchParams) (db.ImportBatchResult, []db.Event, error) {
	s.calls++
	s.sizes = append(s.sizes, len(p.Items))
	if s.calls == s.failAt {
		return db.ImportBatchResult{}, nil, errors.New("import failed")
	}
	return s.Storage.ImportBatch(ctx, p)
}

func TestRunnerDefaultChunksBoundWriterHold(t *testing.T) {
	s := testStore(t)
	b := testBinding(t, s, "example-project", "synthetic")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const itemCount = 201
	a := &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
		p := testPrepared(binding, at)
		p.Batch.Items = nil
		for i := range itemCount {
			p.Batch.Items = append(p.Batch.Items, db.ImportItem{ExternalID: fmt.Sprintf("item-%d", i), Title: "task", Author: "author", Status: "open", CreatedAt: at, UpdatedAt: at})
		}
		return p, nil
	}}
	store := &failureStore{Storage: s}
	r := NewRunner(RunnerConfig{Store: store, Adapter: a, Clock: func() time.Time { return at }})
	_, err := r.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Equal(t, []int{200, 1}, store.sizes)
}

// A bounded finalizer must observe both the binding deadline and parent cancellation.
func TestRunnerBoundedFinalizerContext(t *testing.T) {
	for _, mode := range []string{"deadline", "parent-cancel"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			b := testBinding(t, s, "spoke-project", "synthetic")
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			entered := make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
				p := testPrepared(binding, at)
				p.Finalize = func(ctx context.Context) (db.IssueSyncBinding, error) {
					entered <- struct{}{}
					<-ctx.Done()
					return binding, ctx.Err()
				}
				return p, nil
			}}
			r := NewRunner(RunnerConfig{Store: s, Adapter: a, Clock: func() time.Time { return at }, RunTimeout: time.Second})
			type outcome struct {
				result RunResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() { result, err := r.RunOnce(ctx, b.ID); done <- outcome{result, err} }()
			receive(t, entered)
			want := context.DeadlineExceeded
			if mode == "parent-cancel" {
				cancel()
				want = context.Canceled
			}
			got := receive(t, done)
			require.ErrorIs(t, got.err, want)
			require.Equal(t, 1, got.result.Import.Created)
			failed, err := s.IssueSyncBindingByID(t.Context(), b.ID)
			require.NoError(t, err)
			require.Nil(t, failed.LastCursorAt)
			require.Nil(t, got.result.Status.SyncStartedAt)
		})
	}
}

// Starting success cleanup before a long bounded finalizer falsely fails a completed import.
func TestRunnerBoundedFinalizerSuccessAfterCleanupWindow(t *testing.T) {
	for _, mode := range []string{"success", "remaining-run-deadline"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := testStore(t)
				b := testBinding(t, s, "spoke-project", "synthetic")
				at := time.Now().UTC().Truncate(time.Millisecond)
				a := &testAdapter{prepare: func(_ context.Context, binding db.IssueSyncBinding, _ time.Time) (Prepared, error) {
					p := testPrepared(binding, at)
					p.Finalize = func(ctx context.Context) (db.IssueSyncBinding, error) {
						select {
						case <-ctx.Done():
							return binding, ctx.Err()
						case <-time.After(11 * time.Second):
							return binding, nil
						}
					}
					return p, nil
				}}
				var store db.Storage = s
				runTimeout := 25 * time.Minute
				if mode == "remaining-run-deadline" {
					runTimeout = 12 * time.Second
					store = &delayedSuccessStore{Storage: s, delay: 2 * time.Second}
				}
				r := NewRunner(RunnerConfig{Store: store, Adapter: a, Clock: time.Now, RunTimeout: runTimeout})
				result, err := r.RunOnce(t.Context(), b.ID)
				require.Equal(t, 1, result.Import.Created)
				binding, readErr := s.IssueSyncBindingByID(t.Context(), b.ID)
				require.NoError(t, readErr)
				if mode == "remaining-run-deadline" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Nil(t, binding.LastCursorAt)
					return
				}
				require.NoError(t, err)
				require.Equal(t, &at, binding.LastCursorAt)
				require.Equal(t, &at, result.Binding.LastCursorAt)
				require.NotNil(t, result.Status.LastSuccessAt)
				require.Nil(t, result.Status.LastErrorAt)
				require.Nil(t, result.Status.SyncStartedAt)
			})
		})
	}
}

type delayedSuccessStore struct {
	db.Storage
	delay time.Duration
}

func (s *delayedSuccessStore) RecordIssueSyncSuccess(ctx context.Context, p db.IssueSyncSuccessParams) (db.IssueSyncStatus, error) {
	select {
	case <-ctx.Done():
		return db.IssueSyncStatus{}, ctx.Err()
	case <-time.After(s.delay):
		return s.Storage.RecordIssueSyncSuccess(ctx, p)
	}
}

// completedSuccessStore signals only after the real success record commits.
type completedSuccessStore struct {
	db.Storage
	completed chan db.IssueSyncStatus
	failed    chan db.IssueSyncStatus
}

func (s *completedSuccessStore) RecordIssueSyncSuccess(ctx context.Context, params db.IssueSyncSuccessParams) (db.IssueSyncStatus, error) {
	status, err := s.Storage.RecordIssueSyncSuccess(ctx, params)
	if err == nil {
		s.completed <- status
	}
	return status, err
}

func (s *completedSuccessStore) RecordIssueSyncError(ctx context.Context, params db.IssueSyncErrorParams) (db.IssueSyncStatus, error) {
	status, err := s.Storage.RecordIssueSyncError(ctx, params)
	if err == nil {
		s.failed <- status
	}
	return status, err
}

func TestRunnerFailureLogsProvider(t *testing.T) {
	s := testStore(t)
	testBinding(t, s, "example-project", "synthetic")
	var logs bytes.Buffer
	r := NewRunner(RunnerConfig{Store: s, Logger: slog.New(slog.NewTextHandler(&logs, nil)), Adapter: &testAdapter{prepare: func(context.Context, db.IssueSyncBinding, time.Time) (Prepared, error) {
		return Prepared{}, errors.New("upstream unavailable")
	}}})
	require.Error(t, r.Run(t.Context()))
	require.Contains(t, logs.String(), "issue sync binding failed")
	require.Contains(t, logs.String(), "provider=synthetic")
}

func TestRunnerOutcomeObserver(t *testing.T) {
	s := testStore(t)
	binding := testBinding(t, s, "example-project", "synthetic")
	tracker := NewProgressTracker()
	var outcomes []error
	tracker.OnResult = func(provider string, id int64, err error) {
		require.Equal(t, "synthetic", provider)
		require.Equal(t, binding.ID, id)
		outcomes = append(outcomes, err)
	}
	cause := errors.New("fetch failed")
	adapter := &testAdapter{prepare: func(_ context.Context, b db.IssueSyncBinding, at time.Time) (Prepared, error) {
		if cause != nil {
			return Prepared{}, cause
		}
		return testPrepared(b, at), nil
	}}
	runner := NewRunner(RunnerConfig{Store: s, Adapter: adapter, Progress: tracker})
	for _, next := range []error{cause, cause, nil, cause, context.Canceled} {
		cause = next
		_, err := runner.RunOnce(t.Context(), binding.ID)
		if next != nil {
			require.ErrorIs(t, err, next)
		} else {
			require.NoError(t, err)
		}
	}
	cause = nil
	binding, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: binding.ProjectID, Provider: binding.Provider, SourceKey: binding.SourceKey, RemoteID: binding.RemoteID, DisplayName: binding.DisplayName, Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 300})
	require.NoError(t, err)
	warning := &StatusError{Message: "status read blocked", Blocked: true}
	runner = NewRunner(RunnerConfig{Store: s, Adapter: &statusErrorTestAdapter{testAdapter: adapter, statusErr: warning}, Progress: tracker})
	_, err = runner.RunOnce(t.Context(), binding.ID)
	require.ErrorIs(t, err, warning)

	require.Len(t, outcomes, 6)
	require.ErrorContains(t, outcomes[0], "fetch failed")
	require.ErrorContains(t, outcomes[1], "fetch failed")
	require.Nil(t, outcomes[2])
	require.ErrorContains(t, outcomes[3], "fetch failed")
	require.ErrorIs(t, outcomes[4], context.Canceled)
	require.ErrorIs(t, outcomes[5], warning)
}
