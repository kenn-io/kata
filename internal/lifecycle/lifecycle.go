// Package lifecycle runs kata's long-lived processes as fx applications.
//
// fx orders start and stop hooks by dependency. It leaves four gaps that a
// process holding a database, a file lock and listeners cannot live with, and
// App closes them:
//
//   - A constructor that fails after earlier constructors acquired resources
//     leaves fx with nothing to stop, because no hook has started.
//   - A failed start rolls back with the start context, so a start canceled by
//     a signal stops nothing, and hooks registered after the failed one are
//     never stopped.
//   - A canceled start returns while the start hook fx was running is still
//     going, so stopping right away would stop a component that is starting.
//   - Waiting on fx for shutdown installs fx's own signal handler, which would
//     swallow the second interrupt that kata's CLI uses to force an exit.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// App is an fx application whose stop hooks run on every exit path.
type App struct {
	app      *fx.App
	stops    *stopHooks
	shutdown *shutdowner
}

// New builds the application from opts. When a constructor or invoked
// function fails, New runs the stop hooks registered so far, newest first, and
// returns the failure without fx's dependency-path wrapping. ctx supplies the
// values for that unwinding; its cancellation does not cut the unwinding
// short, the fx stop timeout does.
//
// Components request shutdown through fx.Shutdowner. logger receives fx's
// lifecycle events at debug level; nil discards them.
func New(ctx context.Context, logger *slog.Logger, opts ...fx.Option) (*App, error) {
	a := &App{
		stops:    &stopHooks{starting: make(chan struct{}, 1)},
		shutdown: &shutdowner{requested: make(chan struct{})},
	}
	a.app = fx.New(
		fx.WithLogger(func() fxevent.Logger { return eventLogger(logger) }),
		fx.Decorate(func(lc fx.Lifecycle) fx.Lifecycle {
			a.stops.Lifecycle = lc
			return a.stops
		}),
		fx.Decorate(func(fx.Shutdowner) fx.Shutdowner { return a.shutdown }),
		fx.Options(opts...),
	)
	if err := a.app.Err(); err != nil {
		return nil, withUnwind(dig.RootCause(err), a.unwind(ctx))
	}
	return a, nil
}

func eventLogger(logger *slog.Logger) fxevent.Logger {
	if logger == nil {
		return fxevent.NopLogger
	}
	events := &fxevent.SlogLogger{Logger: logger}
	// Start and Stop return every failure to the caller, which reports it once.
	events.UseLogLevel(slog.LevelDebug)
	events.UseErrorLevel(slog.LevelDebug)
	return events
}

// Start runs the start hooks in registration order. When a hook fails or ctx
// ends first, Start runs every registered stop hook before it returns.
func (a *App) Start(ctx context.Context) error {
	err := a.app.Start(ctx)
	if err == nil {
		return nil
	}
	return withUnwind(err, a.unwind(ctx))
}

// withUnwind adds what the unwinding reported to the failure that caused it.
// A clean unwinding leaves the failure as its own error value.
func withUnwind(err, unwindErr error) error {
	if unwindErr == nil {
		return err
	}
	return errors.Join(err, unwindErr)
}

// Stop runs the stop hooks newest first until ctx ends. A hook still running
// when ctx ends is waited for; hooks after it do not run, because they would
// close what the unfinished hook may still be using.
func (a *App) Stop(ctx context.Context) error {
	a.stops.armed.Store(true)
	// The recorded hook results say more than fx's summary: fx reports only
	// the context error once the deadline passes.
	_ = a.app.Stop(ctx)
	return a.stops.result(ctx)
}

// Done is closed once a component has requested shutdown.
func (a *App) Done() <-chan struct{} { return a.shutdown.requested }

// Run starts the application, waits until ctx ends or a component requests
// shutdown, and stops the application within the fx stop timeout. A stop
// requested before startup finishes is a clean exit.
func (a *App) Run(ctx context.Context) error {
	startCtx, cancelStart := context.WithCancel(ctx)
	go func() {
		select {
		case <-a.Done():
			cancelStart()
		case <-startCtx.Done():
		}
	}()
	err := a.app.Start(startCtx)
	stoppedEarly := startCtx.Err() != nil
	cancelStart()
	if err != nil {
		unwindErr := a.unwind(ctx)
		if stoppedEarly {
			return unwindErr
		}
		return withUnwind(err, unwindErr)
	}

	select {
	case <-ctx.Done():
	case <-a.Done():
	}
	stopCtx, cancel := a.stopContext(ctx)
	defer cancel()
	return a.Stop(stopCtx)
}

// stopContext keeps ctx's values without the cancellation that began the
// shutdown, which the bounded stop must outlive.
func (a *App) stopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), a.app.StopTimeout())
}

func (a *App) unwind(ctx context.Context) error {
	stopCtx, cancel := a.stopContext(ctx)
	defer cancel()
	a.stops.armed.Store(true)
	// fx returns from a canceled start while the start hook it was running
	// is still going. Taking starting waits for that hook, and keeping it
	// stops any later one, so no component is stopped while it starts.
	if !a.stops.startsEnded.Swap(true) {
		select {
		case a.stops.starting <- struct{}{}:
		case <-stopCtx.Done():
			return fmt.Errorf("lifecycle: a start hook is still running: %w", context.Cause(stopCtx))
		}
	}
	a.stops.mu.Lock()
	hooks := a.stops.hooks
	a.stops.mu.Unlock()
	for i := len(hooks) - 1; i >= 0 && stopCtx.Err() == nil; i-- {
		_ = hooks[i].run(stopCtx)
	}
	return a.stops.result(stopCtx)
}

type shutdowner struct {
	once      sync.Once
	requested chan struct{}
}

func (s *shutdowner) Shutdown(...fx.ShutdownOption) error {
	s.once.Do(func() { close(s.requested) })
	return nil
}

// stopHooks records every stop hook so App can run the ones fx will not.
type stopHooks struct {
	fx.Lifecycle
	// armed is false while fx rolls back a failed start. fx runs that
	// rollback under the start context and only for part of the hooks, so the
	// hooks ignore it and App unwinds all of them afterwards.
	armed atomic.Bool
	// starting is held while a start hook runs.
	starting    chan struct{}
	startsEnded atomic.Bool
	mu          sync.Mutex
	hooks       []*stopHook
}

func (s *stopHooks) Append(hook fx.Hook) {
	if start := hook.OnStart; start != nil {
		hook.OnStart = func(ctx context.Context) error {
			select {
			case s.starting <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			defer func() { <-s.starting }()
			return start(ctx)
		}
	}
	if hook.OnStop != nil {
		recorded := &stopHook{stop: hook.OnStop}
		s.mu.Lock()
		s.hooks = append(s.hooks, recorded)
		s.mu.Unlock()
		hook.OnStop = func(ctx context.Context) error {
			if !s.armed.Load() {
				return nil
			}
			return recorded.run(ctx)
		}
	}
	s.Lifecycle.Append(hook)
}

// result reports the hooks that failed and how many never ran. It waits for a
// hook that is still running.
func (s *stopHooks) result(ctx context.Context) error {
	s.mu.Lock()
	hooks := s.hooks
	s.mu.Unlock()
	var errs []error
	skipped := 0
	for _, hook := range slices.Backward(hooks) {
		done, err := hook.outcome()
		if !done {
			skipped++
		}
		errs = append(errs, err)
	}
	if skipped > 0 {
		cause := context.Cause(ctx)
		if cause == nil {
			cause = errors.New("stop did not reach them")
		}
		errs = append(errs, fmt.Errorf("lifecycle: %d stop hooks did not run: %w", skipped, cause))
	}
	return errors.Join(errs...)
}

type stopHook struct {
	stop func(context.Context) error
	mu   sync.Mutex
	done bool
	err  error
}

func (h *stopHook) run(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done {
		h.err = h.stop(ctx)
		h.done = true
	}
	return h.err
}

func (h *stopHook) outcome() (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.done, h.err
}

// OneShot builds the graph from opts, starts it, calls fn with params filled
// from the graph, and stops the graph. P is a type the graph provides or a
// struct embedding fx.In. fx builds only what P needs, so a command that asks
// for no daemon connection never dials one.
//
// OneShot returns fn's error, or the constructor failure that kept fn from
// running, as the same error value the function returned.
func OneShot[P any](ctx context.Context, fn func(context.Context, P) error, opts ...fx.Option) error {
	var params P
	app, err := New(ctx, nil, fx.Options(opts...), fx.Populate(&params))
	if err != nil {
		return err
	}
	if err := app.Start(ctx); err != nil {
		return err
	}
	runErr := fn(ctx, params)
	stopCtx, cancel := app.stopContext(ctx)
	defer cancel()
	stopErr := app.Stop(stopCtx)
	if runErr == nil {
		return stopErr
	}
	return withUnwind(runErr, stopErr)
}
