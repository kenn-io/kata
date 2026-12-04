package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/kata/internal/federationsigning"
)

// Serving is a set of listeners served under one lifecycle. When one listener
// stops on its own, its siblings stop accepting too.
type Serving struct {
	cancel    context.CancelFunc
	servers   []*http.Server
	listeners []net.Listener
	results   chan error

	endOnce sync.Once
	stopped chan struct{}
	// failed is true when a listener stopped serving before Shutdown was
	// called. Written inside endOnce, read after stopped is closed.
	failed bool

	served       atomic.Bool
	shutdownOnce sync.Once
	shutdownErr  error
}

// Prepare builds the handler for every binding without serving any of them.
// It fails when any binding is invalid. The daemon publishes its readiness
// between Prepare and Serve, so a client that got a response can rely on the
// daemon having advertised itself first.
//
// Request contexts derive from ctx, so canceling ctx ends long-lived handlers
// such as event streams. The caller must still call Shutdown to stop
// accepting and to join the handlers.
func (s *Server) Prepare(ctx context.Context, bindings ...ListenerBinding) (*Serving, error) {
	if len(bindings) == 0 {
		return nil, errors.New("server: at least one listener is required")
	}
	handlers := make([]http.Handler, len(bindings))
	for i, binding := range bindings {
		if binding.Listener == nil {
			return nil, errors.New("server: listener is required")
		}
		handler, err := s.HandlerFor(binding.Policy)
		if err != nil {
			return nil, err
		}
		handlers[i] = handler
	}
	serveCtx, cancel := context.WithCancel(ctx)
	serving := newServing(cancel, len(bindings))
	for i, binding := range bindings {
		serving.add(serveCtx, binding.Listener, handlers[i], binding.Policy.Kind == ListenerFederation)
	}
	return serving, nil
}

// Start is Prepare followed by Serve.
func (s *Server) Start(ctx context.Context, bindings ...ListenerBinding) (*Serving, error) {
	serving, err := s.Prepare(ctx, bindings...)
	if err != nil {
		return nil, err
	}
	serving.Serve()
	return serving, nil
}

// StartListener serves the server's default handler, with no listener policy,
// on l. Tests that bind their own loopback listener use it.
func (s *Server) StartListener(ctx context.Context, l net.Listener) *Serving {
	serveCtx, cancel := context.WithCancel(ctx)
	serving := newServing(cancel, 1)
	serving.add(serveCtx, l, s.handler, false)
	serving.Serve()
	return serving
}

func newServing(cancel context.CancelFunc, listeners int) *Serving {
	return &Serving{
		cancel:  cancel,
		results: make(chan error, listeners),
		stopped: make(chan struct{}),
	}
}

func (v *Serving) add(ctx context.Context, l net.Listener, handler http.Handler, restricted bool) {
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Every request is rooted in the serving context so long-lived
		// handlers exit when shutdown begins.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	if restricted {
		server.MaxHeaderBytes = federationsigning.MaxHeaderBytes
		server.ReadTimeout = 60 * time.Second
		server.WriteTimeout = 60 * time.Second
		server.IdleTimeout = 10 * time.Second
	}
	v.servers = append(v.servers, server)
	v.listeners = append(v.listeners, l)
}

// Serve starts serving every prepared listener in the background. Only the
// first call has an effect.
func (v *Serving) Serve() {
	if !v.served.CompareAndSwap(false, true) {
		return
	}
	for i, server := range v.servers {
		go func() {
			err := server.Serve(v.listeners[i])
			if errors.Is(err, http.ErrServerClosed) {
				err = nil
			}
			v.end(true)
			for _, sibling := range v.listeners {
				_ = sibling.Close()
			}
			v.results <- err
		}()
	}
}

// end records which came first, a listener stopping or a shutdown request,
// and ends every request context.
func (v *Serving) end(listenerStopped bool) {
	v.endOnce.Do(func() {
		v.failed = listenerStopped
		v.cancel()
		close(v.stopped)
	})
}

// Stopped is closed when serving ends: a listener stopped on its own or
// Shutdown was called. The owner of a daemon watches it to begin shutdown as
// soon as one listener is lost.
func (v *Serving) Stopped() <-chan struct{} { return v.stopped }

// Shutdown stops accepting connections, ends request contexts, and waits for
// the handlers to return. It reports ErrHTTPHandlersUnjoined when ctx ends
// first; handlers may then still be using the server's dependencies. When a
// listener stopped serving before Shutdown was called, Shutdown also reports
// why. Later calls return the first call's result.
func (v *Serving) Shutdown(ctx context.Context) error {
	v.shutdownOnce.Do(func() { v.shutdownErr = v.shutdown(ctx) })
	return v.shutdownErr
}

func (v *Serving) shutdown(ctx context.Context) error {
	v.end(false)
	if !v.served.Load() {
		return nil
	}
	unjoined := make(chan error, len(v.servers))
	for _, server := range v.servers {
		go func() {
			err := server.Shutdown(ctx)
			// A sibling's failure may have closed this listener already.
			// The listener is quiesced either way; net.ErrClosed does not
			// mean handlers failed to drain.
			if err == nil || errors.Is(err, net.ErrClosed) {
				unjoined <- nil
				return
			}
			unjoined <- errors.Join(fmt.Errorf("%w: %v", ErrHTTPHandlersUnjoined, err), server.Close())
		}()
	}
	var serveErrs, unjoinedErrs []error
	for range v.servers {
		unjoinedErrs = append(unjoinedErrs, <-unjoined)
		serveErrs = append(serveErrs, <-v.results)
	}
	if !v.failed {
		// Shutdown came first, so a listener error is only the close it caused.
		serveErrs = nil
	}
	return errors.Join(errors.Join(serveErrs...), errors.Join(unjoinedErrs...))
}
