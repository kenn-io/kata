// Package testenv provides a per-test harness that boots a real daemon over TCP
// loopback, suitable for integration tests.
package testenv

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	daemonReadyTimeout   = 2 * time.Second
	daemonRequestTimeout = 10 * time.Second
)

// ProjectsStub serves the version gate and project list for CLI and MCP tests.
type ProjectsStub struct {
	Version  string
	Projects http.HandlerFunc
	mu       sync.Mutex
	requests []string
}

func (s *ProjectsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.URL.RequestURI())
	s.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/health":
		if s.Version == "" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, s.Version)
	case "/api/v1/projects":
		s.Projects(w, r)
	default:
		http.NotFound(w, r)
	}
}

// Snapshot returns a copy of all request targets recorded so far.
func (s *ProjectsStub) Snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// Env is a per-test daemon + DB + HTTP client bundle.
type Env struct {
	URL         string
	HTTP        *http.Client
	DB          *sqlitestore.Store
	Home        string
	Broadcaster *daemon.EventBroadcaster
}

// Option configures the test daemon. Applied to a ServerConfig before
// daemon.NewServer; tests use options to opt into non-default policy
// (e.g. throttle enabled) without forking the constructor.
type Option func(*daemon.ServerConfig)

// WithCloseThrottleEnabled tells the test daemon to enforce the sibling-burst
// close throttle, mirroring [close.throttle] enabled=true in
// <KATA_HOME>/config.toml.
func WithCloseThrottleEnabled() Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.CloseThrottle.SiblingBurstEnabled = true
	}
}

// WithCloseThrottleWindow tells the test daemon to use a non-default
// sibling-burst close throttle window.
func WithCloseThrottleWindow(window time.Duration) Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.CloseThrottle.SiblingBurstWindow = window
	}
}

// WithFederationPullOnce installs the synchronous pull callback used when a
// forwarded timed claim follows an issue into another joined project.
func WithFederationPullOnce(pull func(context.Context, db.FederationBinding, config.FederationCredential) error) Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.FederationPullOnce = pull
	}
}

// WithAuthToken tells the test daemon to enforce bearer-token auth with the
// given token. Tests using env.HTTP directly must set the Authorization
// header on every request except /ping and /health. Tests that drive the
// client package (or any helper built on top of it) get the header
// for free because the option also exports KATA_AUTH_TOKEN into the test
// process so client-side construction resolves the same token via
// client.NewHTTPClient.
func WithAuthToken(token string) Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.Auth.Token = token
	}
}

// WithRequireTokenIdentity enables DB-backed bearer identity for tests.
func WithRequireTokenIdentity() Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.Auth.RequireTokenIdentity = true
	}
}

// WithRootSigning makes the test daemon sign native root receipts with the
// given key under the store's own signing authority, mirroring a
// RootSigning-enabled hub. Tests keep the matching public key to pin and
// verify receipts.
func WithRootSigning(key ed25519.PrivateKey) Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.RootSigning = daemon.NewRootSigning(db.RootAttributionSigner{AuthorityUID: cfg.DB.InstanceUID(), PrivateKey: key})
	}
}

// applyClientAuthEnv mirrors the WithAuthToken value into the
// KATA_AUTH_TOKEN env var inside the test process so any in-process
// client construction picks the token up automatically. Called by
// New / NewFromDB after options are folded into cfg.
func applyClientAuthEnv(t testing.TB, cfg daemon.ServerConfig) {
	t.Helper()
	if cfg.Auth.Token != "" {
		t.Setenv("KATA_AUTH_TOKEN", cfg.Auth.Token)
	}
}

// WithInsecureReadonly enables the dev escape hatch in the test daemon.
func WithInsecureReadonly() Option {
	return func(cfg *daemon.ServerConfig) {
		cfg.InsecureReadonly = true
	}
}

// New launches a daemon listening on a free loopback port. The DB lives under
// a temp KATA_HOME. Cleanup is wired via t.Cleanup.
func New(t testing.TB, opts ...Option) *Env {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DB", filepath.Join(home, "kata.db"))

	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	url, client, bcast := serveDaemon(t, d, opts...)
	return &Env{URL: url, HTTP: client, DB: d, Home: home, Broadcaster: bcast}
}

// NewFromDB launches a daemon backed by an existing SQLite database file. Use
// this when verifying the contents of a DB produced by import/restore flows.
// KATA_HOME is not modified — the caller's environment is preserved.
func NewFromDB(t *testing.T, dbPath string) *Env {
	t.Helper()
	ctx := t.Context()
	d, err := sqlitestore.Open(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	url, client, bcast := serveDaemon(t, d)
	return &Env{URL: url, HTTP: client, DB: d, Home: filepath.Dir(dbPath), Broadcaster: bcast}
}

// PhysicalPath returns path with its parent directory spelled the way the
// filesystem canonically reports it. On Windows this expands 8.3 short names,
// such as RUNNER~1, to the long spelling returned by tokenfile.Reserve.
func PhysicalPath(t *testing.T, path string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	require.NoError(t, err)
	return filepath.Join(parent, filepath.Base(path))
}

// Get issues GET env.URL+path, reads and closes the response body, and returns
// the status code paired with the body bytes. Errors fail the test.
func (e *Env) Get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.URL+path, nil)
	require.NoError(t, err)
	resp, err := e.HTTP.Do(req) //nolint:gosec // test helper against loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// RequireOK GETs path, asserts the response is 200, and returns the body.
func (e *Env) RequireOK(t *testing.T, path string) []byte {
	t.Helper()
	status, body := e.Get(t, path)
	require.Equalf(t, http.StatusOK, status, "GET %s expected 200, got %d: %s", path, status, body)
	return body
}

// serveDaemon binds a loopback listener, runs the daemon against d in a
// background goroutine, and waits for /ping to return 200. Cleanup (server
// shutdown wait) is wired via t.Cleanup. Callers are responsible for closing d
// in a separately registered cleanup so LIFO ordering closes the DB after
// Serve returns.
func serveDaemon(t testing.TB, d *sqlitestore.Store, opts ...Option) (string, *http.Client, *daemon.EventBroadcaster) {
	t.Helper()
	// Bind the listener once and hand it directly to Server.Serve so no other
	// process can grab the port between bind and serve (the close-then-reopen
	// pattern has a TOCTOU race).
	tcp, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := &trackingListener{Listener: tcp, conns: map[*trackedConn]struct{}{}}
	addr := l.Addr().(*net.TCPAddr).String() //nolint:forcetypeassert // a "tcp" listener always returns *net.TCPAddr

	bcast := daemon.NewEventBroadcaster()
	cfg := daemon.ServerConfig{
		DB:          d,
		StartedAt:   time.Now().UTC(),
		Broadcaster: bcast,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	applyClientAuthEnv(t, cfg)
	srv := daemon.NewServer(cfg)

	// t.Context() is canceled before cleanups run; later-registered cleanups
	// may still call the daemon, so this cleanup owns the shutdown instead.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, l)
	}()
	t.Cleanup(func() {
		cancel()
		l.closeUnused()
		<-done
	})

	// Wait for /ping to answer with 200; if the daemon never becomes ready, or
	// if some other service won the port and answered with a non-200, fail
	// loudly here rather than letting the test report a confusing failure on
	// its first real request.
	url := "http://" + addr
	deadline := time.Now().Add(daemonReadyTimeout)
	probeClient := &http.Client{Timeout: daemonReadyTimeout}
	apiClient, err := generated.NewDefaultClient(url, runtime.WithHTTPClient(testenvProbeRequestDoer{probeClient}))
	require.NoError(t, err)
	var lastErr error
	ready := false
	for time.Now().Before(deadline) {
		ping, err := apiClient.Ping(ctx)
		if err == nil && ping != nil && ping.Ok && ping.Service == "kata" {
			ready = true
			break
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("unexpected /ping response")
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.Truef(t, ready, "daemon did not become ready within %s: %v", daemonReadyTimeout, lastErr)
	client := &http.Client{Timeout: daemonRequestTimeout}
	return url, client, bcast
}

type testenvProbeRequestDoer struct{ client *http.Client }

func (d testenvProbeRequestDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return d.client.Do(req.WithContext(ctx)) //nolint:gosec // The URL targets this helper's test-owned loopback listener.
}

// trackingListener lets cleanup close connections that never sent a byte.
// http.Server.Shutdown treats those as active for 5s, and client transports
// leave them behind when a racing dial loses to a reused connection.
type trackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func (l *trackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tracked := &trackedConn{Conn: conn, listener: l}
	l.mu.Lock()
	l.conns[tracked] = struct{}{}
	l.mu.Unlock()
	return tracked, nil
}

func (l *trackingListener) closeUnused() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for conn := range l.conns {
		if !conn.used.Load() {
			_ = conn.Conn.Close()
		}
	}
}

type trackedConn struct {
	net.Conn
	listener *trackingListener
	used     atomic.Bool
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.used.Store(true)
	}
	return n, err
}

func (c *trackedConn) Close() error {
	c.listener.mu.Lock()
	delete(c.listener.conns, c)
	c.listener.mu.Unlock()
	return c.Conn.Close()
}
