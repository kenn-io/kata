package clitest

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
)

// MemoryServer is an HTTP server that never leaves the test process. It opens no
// port. The CLI's own HTTP client reaches it, because that client copies the
// default transport.
type MemoryServer struct {
	URL string

	server    *http.Server
	listener  *pipeListener
	served    chan struct{}
	admit     sync.Mutex // guards closing and handlers.Add
	closing   bool
	handlers  sync.WaitGroup
	closeOnce sync.Once
}

var memoryServers struct {
	sync.Mutex
	byAddress map[string]*pipeListener
	next      int
	real      http.RoundTripper
}

// NewMemoryServer serves handler until the test ends. While any MemoryServer
// runs, a request to another address fails.
func NewMemoryServer(t testing.TB, handler http.Handler) *MemoryServer {
	t.Helper()
	l := &pipeListener{dial: make(chan net.Conn), closed: make(chan struct{})}
	memoryServers.Lock()
	if len(memoryServers.byAddress) == 0 {
		memoryServers.byAddress = map[string]*pipeListener{}
		memoryServers.real = http.DefaultTransport
		transport := &http.Transport{}
		if t, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = t.Clone() // Keep the timeouts that a test has set.
		}
		transport.Proxy, transport.DialContext = nil, dialMemoryServer
		http.DefaultTransport = transport
	}
	memoryServers.next++
	l.address = pipeAddr(fmt.Sprintf("127.0.0.1:%d", memoryServers.next%65535+1))
	memoryServers.byAddress[l.address.String()] = l
	memoryServers.Unlock()
	s := &MemoryServer{URL: "http://" + l.address.String(), listener: l, served: make(chan struct{})}
	s.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // G112: only this test process can connect.
		s.admit.Lock()
		closing := s.closing
		if !closing {
			s.handlers.Add(1)
		}
		s.admit.Unlock()
		if closing {
			return
		}
		defer s.handlers.Done()
		handler.ServeHTTP(w, r)
	})}
	go func() { defer close(s.served); _ = s.server.Serve(l) }()
	t.Cleanup(s.Close)
	return s
}

// Client returns a client that can reach the server.
func (s *MemoryServer) Client() *http.Client { return &http.Client{Transport: http.DefaultTransport} }

// Close stops the server, ends its connections, and waits for its handlers. It is
// safe to call twice.
func (s *MemoryServer) Close() {
	s.closeOnce.Do(func() {
		s.admit.Lock()
		s.closing = true
		s.admit.Unlock()
		_ = s.server.Close()
		<-s.served
		s.handlers.Wait()
		memoryServers.Lock()
		defer memoryServers.Unlock()
		delete(memoryServers.byAddress, s.listener.address.String())
		if len(memoryServers.byAddress) == 0 {
			http.DefaultTransport = memoryServers.real
		}
	})
}

func dialMemoryServer(ctx context.Context, network, address string) (net.Conn, error) {
	refused := &net.OpError{Op: "dial", Net: network, Addr: pipeAddr(address), Err: errRefused}
	memoryServers.Lock()
	l := memoryServers.byAddress[address]
	memoryServers.Unlock()
	if l == nil {
		return nil, refused
	}
	select {
	case client := <-l.dial:
		return client, nil
	case <-l.closed:
		return nil, refused
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeListener struct {
	dial    chan net.Conn // the client ends of accepted connections
	closed  chan struct{}
	once    sync.Once
	address pipeAddr
}

// Accept makes the connection, because a server outside a synctest bubble cannot
// use a pipe that a client made inside it.
func (l *pipeListener) Accept() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.dial <- client:
		return server, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.address }

type pipeAddr string

func (pipeAddr) Network() string  { return "tcp" }
func (a pipeAddr) String() string { return string(a) }
