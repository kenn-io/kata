package clitest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// FakeDaemon answers a command's API requests from memory. It has no database,
// no network port and no other process, so a test of flags, requests or output
// needs nothing else. A request that the test did not expect fails the test.
type FakeDaemon struct {
	// Dir is the folder that commands run in.
	Dir string

	t        testing.TB
	mux      *http.ServeMux
	mu       sync.Mutex
	requests []APIRequest
}

// APIRequest is a request that a command sent to a FakeDaemon.
type APIRequest struct {
	Method, Path string
	Query        url.Values
	Header       http.Header
	Body         []byte
}

// Decode reads the JSON body of the request into out.
func (r APIRequest) Decode(t testing.TB, out any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(r.Body, out), string(r.Body))
}

const fakeDaemonURL = "http://127.0.0.1:1"

// NewFakeDaemon starts a FakeDaemon that answers no requests yet. Commands reach
// it until the test ends.
func NewFakeDaemon(t testing.TB) *FakeDaemon {
	t.Helper()
	ResetFlags(t)
	d := &FakeDaemon{Dir: t.TempDir(), t: t, mux: http.NewServeMux()}
	d.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotImplemented)
	})
	connections := &pipeListener{accept: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: http.HandlerFunc(d.serve)} //nolint:gosec // G112: only this test connects.
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(connections) }()
	previous := http.DefaultTransport
	// The CLI copies the default transport, so its own client code still runs.
	http.DefaultTransport = &http.Transport{DialContext: connections.dial}
	t.Cleanup(func() {
		http.DefaultTransport = previous
		_ = server.Close()
		<-served
	})
	return d
}

func (d *FakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		d.t.Errorf("read request body: %v", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	d.mu.Lock()
	d.requests = append(d.requests, APIRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone(), Body: body})
	d.mu.Unlock()
	d.mux.ServeHTTP(w, r)
}

// Respond answers requests that match an http.ServeMux pattern with a value.
// Pass the response type that the daemon uses for the route, from internal/api,
// so that the test breaks when the API changes. Only its Body is sent.
func (d *FakeDaemon) Respond(pattern string, response any) {
	d.RespondStatus(pattern, http.StatusOK, response)
}

// RespondStatus is Respond with a status code, for errors.
func (d *FakeDaemon) RespondStatus(pattern string, status int, response any) {
	d.t.Helper()
	d.Handle(pattern, func(w http.ResponseWriter, _ *http.Request) { WriteJSON(w, status, response) })
}

// WriteJSON sends a JSON response, for use in a FakeDaemon handler. Of a response
// type from internal/api it sends only the Body, as the daemon does.
func WriteJSON(w http.ResponseWriter, status int, response any) {
	if v := reflect.Indirect(reflect.ValueOf(response)); v.Kind() == reflect.Struct {
		if body := v.FieldByName("Body"); body.IsValid() {
			response = body.Interface()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, response); err != nil {
		panic(err)
	}
}

// Handle answers requests that match an http.ServeMux pattern with a handler, for
// streams, delays and answers that depend on the request.
func (d *FakeDaemon) Handle(pattern string, handler http.HandlerFunc) {
	d.mux.HandleFunc(pattern, handler)
}

// Requests returns the requests with this method and path, in the order in which
// they arrived.
func (d *FakeDaemon) Requests(method, path string) []APIRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []APIRequest
	for _, r := range d.requests {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// Request returns the only request with this method and path.
func (d *FakeDaemon) Request(method, path string) APIRequest {
	d.t.Helper()
	found := d.Requests(method, path)
	require.Len(d.t, found, 1, "%s %s", method, path)
	return found[0]
}

// Context returns a context whose commands use this daemon.
func (d *FakeDaemon) Context() context.Context {
	return ContextWithBaseURL(d.t.Context(), fakeDaemonURL)
}

// Run runs a command in Dir and returns its output and error streams.
func (d *FakeDaemon) Run(args ...string) (stdout, stderr string, err error) {
	d.t.Helper()
	ResetFlags(d.t)
	cmd := NewRootCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	cmd.SetContext(d.Context())
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

// Output runs a command that must succeed and returns what it printed.
func (d *FakeDaemon) Output(args ...string) string {
	d.t.Helper()
	out, errOut, err := d.Run(args...)
	require.NoError(d.t, err, errOut)
	return out
}

// pipeListener accepts connections that never leave the process.
type pipeListener struct {
	accept chan net.Conn
	closed chan struct{}
	once   sync.Once
}

var errPipeClosed = errors.New("fake daemon stopped")

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.accept <- server:
		return client, nil
	case <-l.closed:
		return nil, errPipeClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accept:
		return c, nil
	case <-l.closed:
		return nil, errPipeClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
