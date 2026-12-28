package daemoncmd

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"
)

func TestDaemonWorkerGroupJoinsCancelledWorkers(t *testing.T) {
	group := NewDaemonWorkerGroup()
	workerCtx, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	group.Go(func() {
		<-workerCtx.Done()
		close(exited)
	})

	cancel()
	waitCtx, waitCancel := context.WithTimeout(t.Context(), time.Second)
	defer waitCancel()
	if !group.Wait(waitCtx) {
		stacktest.Dump(t)
		t.Fatal("worker group did not join cancelled workers")
	}
	select {
	case <-exited:
	default:
		t.Fatal("Wait returned before worker exited")
	}
}

func TestDaemonWorkerGroupReportsUnjoinedWorker(t *testing.T) {
	group := NewDaemonWorkerGroup()
	release := make(chan struct{})
	group.Go(func() { <-release })

	waitCtx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, group.Wait(waitCtx))
	close(release)
}

type testHookShutdown struct {
	started  chan struct{}
	release  chan struct{}
	draining atomic.Bool
}

func (s *testHookShutdown) BeginProducerDrain() { s.draining.Store(true) }

func (s *testHookShutdown) Shutdown(ctx context.Context) error {
	close(s.started)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDaemonShutdownCoordinatorDrainsHookProducersBeforeStoppingHooks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	workers := NewDaemonWorkerGroup()
	workerCanceled := make(chan struct{})
	releaseWorker := make(chan struct{})
	workerExited := make(chan struct{})
	require.True(t, workers.Go(func() {
		<-ctx.Done()
		close(workerCanceled)
		<-releaseWorker
		close(workerExited)
	}))
	hooks := &testHookShutdown{started: make(chan struct{}), release: make(chan struct{})}
	var admissionStopped atomic.Bool
	var producerDrainStartedBeforeAdmissionStop atomic.Bool
	shutdown := startDaemonShutdownCoordinator(
		ctx, cancel, workers, hooks, func() {
			producerDrainStartedBeforeAdmissionStop.Store(hooks.draining.Load())
			admissionStopped.Store(true)
		}, time.Second,
	)

	shutdown.Trigger()
	require.True(t, admissionStopped.Load(), "Trigger must synchronously stop admission")
	require.True(t, producerDrainStartedBeforeAdmissionStop.Load(), "hook handoffs must remain open before idle admission stops")
	select {
	case <-workerCanceled:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("worker did not observe root cancellation")
	}
	shutdown.HTTPHandlersDone(true)
	select {
	case <-hooks.started:
		t.Fatal("hook shutdown started before background producers drained")
	case <-time.After(20 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; releaseWorker holds a background producer, so hook shutdown must not start
	}
	close(releaseWorker)
	select {
	case <-hooks.started:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("hook shutdown did not start after all producers drained")
	}
	close(hooks.release)
	result := shutdown.Wait()
	require.NoError(t, result.Err())
	select {
	case <-workerExited:
	default:
		t.Fatal("shutdown completed before worker exit")
	}
}

func TestDaemonShutdownCoordinatorWaitsForHTTPHandlersBeforeStoppingHooks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	hooks := &testHookShutdown{started: make(chan struct{}), release: make(chan struct{})}
	shutdown := startDaemonShutdownCoordinator(
		ctx, cancel, NewDaemonWorkerGroup(), hooks, nil, time.Second,
	)

	shutdown.Trigger()
	select {
	case <-hooks.started:
		t.Fatal("hook shutdown started before HTTP handlers drained")
	case <-time.After(20 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; HTTP handlers have not drained, so hook shutdown must not start
	}
	shutdown.HTTPHandlersDone(true)
	select {
	case <-hooks.started:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("hook shutdown did not start after HTTP handlers drained")
	}
	close(hooks.release)
	require.NoError(t, shutdown.Wait().Err())
}

func TestDaemonShutdownCoordinatorRejectsReadinessAfterShutdownStarts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	shutdown := startDaemonShutdownCoordinator(
		ctx,
		cancel,
		NewDaemonWorkerGroup(),
		nil,
		nil,
		time.Second,
	)

	shutdown.Trigger()
	shutdown.HTTPHandlersDone(true)
	published := false
	err := shutdown.PublishReady(ctx, func() error {
		published = true
		return nil
	})

	require.ErrorIs(t, err, errDaemonStoppingBeforeReady)
	require.False(t, published)
	require.NoError(t, shutdown.Wait().Err())
}

func TestDaemonShutdownCoordinatorLetsInFlightReadinessWinBeforeShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	shutdown := startDaemonShutdownCoordinator(
		ctx,
		cancel,
		NewDaemonWorkerGroup(),
		nil,
		nil,
		time.Second,
	)

	publishStarted := make(chan struct{})
	releasePublish := make(chan struct{})
	publishDone := make(chan error, 1)
	go func() {
		publishDone <- shutdown.PublishReady(ctx, func() error {
			close(publishStarted)
			<-releasePublish
			return nil
		})
	}()
	select {
	case <-publishStarted:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("readiness publication did not start")
	}

	triggerDone := make(chan struct{})
	go func() {
		shutdown.Trigger()
		close(triggerDone)
	}()
	select {
	case <-ctx.Done():
		t.Fatal("shutdown overtook readiness publication inside the lifecycle gate")
	case <-time.After(20 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; releasePublish holds readiness publication inside the lifecycle gate
	}

	close(releasePublish)
	require.NoError(t, <-publishDone)
	select {
	case <-triggerDone:
	case <-time.After(time.Second):
		stacktest.Dump(t)
		t.Fatal("shutdown did not continue after readiness publication")
	}
	shutdown.HTTPHandlersDone(true)
	require.NoError(t, shutdown.Wait().Err())
}

func TestDaemonShutdownCoordinatorSkipsHookShutdownWhenWorkerRemainsUnjoined(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	workers := NewDaemonWorkerGroup()
	workerRelease := make(chan struct{})
	require.True(t, workers.Go(func() { <-workerRelease }))
	hooks := &testHookShutdown{started: make(chan struct{}), release: make(chan struct{})}
	cleanupStarted := make(chan struct{})
	shutdown := startDaemonShutdownCoordinator(
		ctx,
		cancel,
		workers,
		hooks,
		nil,
		20*time.Millisecond, //nolint:kennlint // deadlinetest: held producers exhaust the shared shutdown deadline; unsafe cleanup is the asserted result
		func(cleanupCtx context.Context) bool {
			close(cleanupStarted)
			<-cleanupCtx.Done()
			return false
		},
	)

	shutdown.Trigger()
	shutdown.HTTPHandlersDone(true)
	result := shutdown.Wait()
	require.False(t, result.SafeToCloseDependencies())
	require.ErrorContains(t, result.Err(), "background workers")
	require.ErrorContains(t, result.Err(), "platform cleanup")
	require.True(t, errors.Is(result.Err(), context.DeadlineExceeded))
	select {
	case <-hooks.started:
		t.Fatal("hook shutdown must not seal the queue while a producer remains unjoined")
	default:
	}
	select {
	case <-cleanupStarted:
	default:
		t.Fatal("platform cleanup did not start under the shared deadline")
	}
	close(workerRelease)
}

func TestDaemonShutdownCoordinatorSkipsHookShutdownWhenHTTPRemainsUnjoined(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	hooks := &testHookShutdown{started: make(chan struct{}), release: make(chan struct{})}
	shutdown := startDaemonShutdownCoordinator(
		ctx,
		cancel,
		NewDaemonWorkerGroup(),
		hooks,
		nil,
		20*time.Millisecond, //nolint:kennlint // deadlinetest: held producers exhaust the shared shutdown deadline; unsafe cleanup is the asserted result
	)

	shutdown.Trigger()
	shutdown.HTTPHandlersDone(false)
	result := shutdown.Wait()
	require.False(t, result.SafeToCloseDependencies())
	require.ErrorContains(t, result.Err(), "HTTP handlers")
	select {
	case <-hooks.started:
		t.Fatal("hook shutdown must not seal the queue while an HTTP producer remains unjoined")
	default:
	}
}

func TestDeferredDaemonWorkerGroup(t *testing.T) {
	t.Run("holds_workers_until_start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			group := NewDaemonWorkerGroup()
			group.Hold()
			var ran atomic.Int32
			require.True(t, group.Go(func() { ran.Add(1) }))
			require.True(t, group.Go(func() { ran.Add(1) }))
			synctest.Wait()
			require.Zero(t, ran.Load(), "queued workers must not start before Start is called")

			group.Start()
			synctest.Wait()
			require.Equal(t, int32(2), ran.Load())

			require.True(t, group.Go(func() { ran.Add(1) }))
			synctest.Wait()
			require.Equal(t, int32(3), ran.Load(), "workers added after Start must run immediately")
			require.True(t, group.Wait(t.Context()))
		})
	})

	t.Run("drops_queued_workers_on_early_wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			group := NewDaemonWorkerGroup()
			group.Hold()
			var ran atomic.Int32
			require.True(t, group.Go(func() { ran.Add(1) }))
			require.True(t, group.Wait(t.Context()))
			group.Start()
			synctest.Wait()
			require.Zero(t, ran.Load(), "workers queued before an early shutdown must never start")
			require.False(t, group.Go(func() { ran.Add(1) }))
		})
	})
}
