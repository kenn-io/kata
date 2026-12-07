package main

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/kit/lifecycle"
)

// daemonRunFixture runs daemonRun's order against stand-ins for the steps.
// Stopping the hook dispatcher is registered first, as it is in the daemon:
// it must be the last of these to stop.
type daemonRunFixture struct {
	mu     sync.Mutex
	events []string

	life   context.Context
	cancel context.CancelFunc
	// releaseWorker and releaseHandlers hold a worker and the HTTP handlers
	// past cancellation until closed.
	releaseWorker   chan struct{}
	releaseHandlers chan struct{}
	// crash makes the backup worker panic.
	crash chan struct{}
	app   *lifecycle.App
}

func (f *daemonRunFixture) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *daemonRunFixture) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *daemonRunFixture) BeginProducerDrain() { f.record("hook producers draining") }

func newDaemonRunFixture(t *testing.T) *daemonRunFixture {
	t.Helper()
	f := &daemonRunFixture{
		releaseWorker: make(chan struct{}), releaseHandlers: make(chan struct{}), crash: make(chan struct{}),
	}
	f.life, f.cancel = context.WithCancel(t.Context())
	workers := lifecycle.NewWorkers()
	workers.Hold()
	workers.Go("sync", func() {
		f.record("worker started")
		<-f.life.Done()
		<-f.releaseWorker
		f.record("worker exited")
	})
	workers.Go("backup", func() {
		select {
		case <-f.crash:
			panic("boom")
		case <-f.life.Done():
		}
	})
	app, err := lifecycle.New(t.Context(), nil, fx.StopTimeout(time.Minute), fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
		lc.Append(fx.StopHook(func() { f.record("hooks stopped") }))
		daemonRun{
			workers:       workers,
			shutdown:      func() { _ = shutdown.Shutdown() },
			producers:     f,
			stopAdmission: func() { f.record("idle admission sealed") },
			cancel: func() {
				f.record("lifetime canceled")
				f.cancel()
			},
			serve: func(context.Context) error {
				f.record("ready")
				return nil
			},
			stopServing: func(ctx context.Context) error {
				select {
				case <-f.releaseHandlers:
					f.record("handlers joined")
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			},
		}.register(lc)
	}))
	require.NoError(t, err)
	f.app = app
	return f
}

func TestDaemonStartsWorkersAfterReadinessAndStopsHooksLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDaemonRunFixture(t)
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- f.app.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, []string{"ready", "worker started"}, f.recorded())

		stop()
		synctest.Wait()
		require.Equal(t, []string{
			"ready", "worker started",
			"hook producers draining", "idle admission sealed", "lifetime canceled",
		}, f.recorded(), "the drain must open hook handoff before it seals admission and cancels work")

		close(f.releaseHandlers)
		synctest.Wait()
		require.NotContains(t, f.recorded(), "hooks stopped", "hooks stopped while a worker could still enqueue")

		close(f.releaseWorker)
		require.NoError(t, <-done)
		require.Equal(t, []string{"handlers joined", "worker exited", "hooks stopped"}, f.recorded()[5:])
	})
}

func TestDaemonKeepsHooksRunningWhenProducerOutlivesShutdownDeadline(t *testing.T) {
	for _, tt := range []struct {
		name    string
		release func(*daemonRunFixture)
		message string
	}{
		{
			name:    "worker",
			release: func(f *daemonRunFixture) { close(f.releaseHandlers) },
			message: "workers did not stop: sync",
		},
		{
			name:    "http_handler",
			release: func(f *daemonRunFixture) { close(f.releaseWorker) },
			message: "context deadline exceeded",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newDaemonRunFixture(t)
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- f.app.Run(ctx) }()
				synctest.Wait()
				tt.release(f)

				stop()
				err := <-done

				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorContains(t, err, tt.message)
				require.NotContains(t, f.recorded(), "hooks stopped", "hooks stopped while a producer was still running")
				select {
				case <-f.releaseWorker:
				default:
					close(f.releaseWorker)
				}
			})
		})
	}
}

func TestDaemonStopsAndReportsAWorkerThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDaemonRunFixture(t)
		close(f.releaseWorker)
		close(f.releaseHandlers)
		done := make(chan error, 1)
		go func() { done <- f.app.Run(t.Context()) }()
		synctest.Wait()

		close(f.crash)

		require.ErrorContains(t, <-done, "worker backup: panic: boom")
		require.Contains(t, f.recorded(), "hooks stopped", "the daemon must stop every component in order")
	})
}
