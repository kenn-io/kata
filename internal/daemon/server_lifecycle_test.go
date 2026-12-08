package daemon

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// pipeListener serves in-memory connections so these tests run on synctest's
// virtual clock: "the handler has not returned yet" is a settled fact there,
// not a guess about how long to wait.
type pipeListener struct {
	conns    chan net.Conn
	closed   chan struct{}
	once     sync.Once
	closeErr error
	accepts  atomic.Int32
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.closeErr
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

// get sends one GET through the listener and reports the transport error.
func (l *pipeListener) get(ctx context.Context) error {
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		select {
		case l.conns <- server:
			return client, nil
		case <-l.closed:
			return nil, net.ErrClosed
		}
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://daemon.example/", nil)
	if err != nil {
		return err
	}
	response, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

// heldHandler blocks every request until release is closed.
type heldHandler struct {
	entered chan struct{}
	release chan struct{}
}

func newHeldHandler() *heldHandler {
	return &heldHandler{entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *heldHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	close(h.entered)
	<-h.release
	w.WriteHeader(http.StatusNoContent)
}

func TestShutdownWaitsForActiveHandler(t *testing.T) {
	for _, tt := range []struct {
		name     string
		closeErr error
	}{
		{name: "plain"},
		// A sibling may already have closed the listener. That is not a
		// handler that failed to drain.
		{name: "listener_already_closed", closeErr: net.ErrClosed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listener := newPipeListener()
				listener.closeErr = tt.closeErr
				handler := newHeldHandler()
				serving := (&Server{handler: handler}).StartListener(t.Context(), listener)

				response := make(chan error, 1)
				go func() { response <- listener.get(t.Context()) }()
				<-handler.entered

				shutdown := make(chan error, 1)
				go func() { shutdown <- serving.Shutdown(t.Context()) }()
				synctest.Wait()
				select {
				case err := <-shutdown:
					t.Fatalf("Shutdown returned before the active handler completed: %v", err)
				default:
				}

				close(handler.release)
				require.NoError(t, <-shutdown)
				require.NoError(t, <-response)
			})
		})
	}
}

func TestShutdownReportsHandlerThatOutlivesDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		handler := newHeldHandler()
		serving := (&Server{handler: handler}).StartListener(t.Context(), listener)

		response := make(chan error, 1)
		go func() { response <- listener.get(t.Context()) }()
		<-handler.entered

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		require.ErrorIs(t, serving.Shutdown(ctx), ErrHTTPHandlersUnjoined)

		close(handler.release)
		<-response
	})
}

func TestStoppedListenerEndsServingBeforeHandlersDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newPipeListener(), newPipeListener()
		handler := newHeldHandler()
		serving, err := (&Server{handler: handler}).Start(t.Context(),
			ListenerBinding{Listener: first, Policy: ListenerPolicy{Kind: ListenerSocket}},
			ListenerBinding{Listener: second, Policy: ListenerPolicy{Kind: ListenerSocket}},
		)
		require.NoError(t, err)

		response := make(chan error, 1)
		go func() { response <- second.get(t.Context()) }()
		<-handler.entered

		require.NoError(t, first.Close())
		<-serving.Stopped()
		synctest.Wait()
		select {
		case <-second.closed:
		default:
			t.Fatal("the sibling listener kept accepting after the first one stopped")
		}

		shutdown := make(chan error, 1)
		go func() { shutdown <- serving.Shutdown(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-shutdown:
			t.Fatalf("Shutdown returned before the sibling handler drained: %v", err)
		default:
		}

		close(handler.release)
		require.ErrorIs(t, <-shutdown, net.ErrClosed)
		<-response
	})
}

func TestStartServesNothingWhenBindingIsInvalid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		valid, invalid := newPipeListener(), newPipeListener()

		serving, err := (&Server{handler: http.NotFoundHandler()}).Start(t.Context(),
			ListenerBinding{Listener: valid, Policy: ListenerPolicy{Kind: ListenerSocket}},
			ListenerBinding{Listener: invalid, Policy: ListenerPolicy{
				Kind:                  ListenerBrowser,
				RequireBrowserSession: true,
			}},
		)

		require.ErrorContains(t, err, "requires a web session manager")
		require.Nil(t, serving)
		synctest.Wait()
		require.Zero(t, valid.accepts.Load(), "the valid listener was served although its sibling was rejected")
	})
}

func TestPreparedListenerAcceptsNothingUntilServe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		server := &Server{handler: http.NotFoundHandler()}
		binding := ListenerBinding{Listener: listener, Policy: ListenerPolicy{Kind: ListenerSocket}}

		serving, err := server.Prepare(t.Context(), binding)
		require.NoError(t, err)
		synctest.Wait()
		require.Zero(t, listener.accepts.Load(), "a prepared listener served before readiness could be published")

		serving.Serve()
		synctest.Wait()
		require.EqualValues(t, 1, listener.accepts.Load())
		require.NoError(t, serving.Shutdown(t.Context()))
	})
}

func TestShutdownOfPreparedListenerThatNeverServed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &Server{handler: http.NotFoundHandler()}
		serving, err := server.Prepare(t.Context(), ListenerBinding{
			Listener: newPipeListener(),
			Policy:   ListenerPolicy{Kind: ListenerSocket},
		})
		require.NoError(t, err)

		require.NoError(t, serving.Shutdown(t.Context()))
	})
}
