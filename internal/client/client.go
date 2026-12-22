// Package client resolves a running kata daemon and builds matching
// *http.Clients for both unix-socket and tcp endpoints. Both the kata CLI
// (cmd/kata) and the kata TUI (internal/tui) consume this so the discovery
// rules — runtime-file scan, alive-pid filter, /ping handshake, magic
// http://kata.invalid base URL for unix transport — stay in one place.
package client

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/shellquote"
	kitdaemon "go.kenn.io/kit/daemon"
)

// UnixBase is the synthetic base URL used when the daemon listens on a Unix
// socket. NewHTTPClient/NewStreamingClient detect this prefix and route
// requests through a unix-socket transport instead of TCP DNS.
const UnixBase = "http://kata.invalid"

const (
	// HTTPTimeoutEnvVar configures non-streaming request and configured-remote
	// probe budgets.
	HTTPTimeoutEnvVar = "KATA_HTTP_TIMEOUT"

	// DefaultHTTPTimeout is the normal non-streaming request and
	// configured-remote probe budget.
	DefaultHTTPTimeout = 5 * time.Second
)

// ParseHTTPTimeout parses a positive Go duration, returning fallback for an
// empty or invalid value. Invalid non-empty values also return an error so
// interactive callers can decide whether and where to warn.
func ParseHTTPTimeout(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fallback, fmt.Errorf("parse HTTP timeout %q: %w", raw, err)
	}
	if d <= 0 {
		return fallback, fmt.Errorf("HTTP timeout must be positive, got %q", raw)
	}
	return d, nil
}

// PingInfo is the live daemon identity returned by /api/v1/ping.
type PingInfo struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
	Version string `json:"version"`
	PID     int    `json:"pid,omitzero"`
}

// ErrLocalDaemonUnreachable identifies a live local daemon process whose
// recorded endpoint could not be reached.
var ErrLocalDaemonUnreachable = errors.New("local daemon is unreachable")

// LocalDaemonUnreachableError retains the failed process and its evidence paths.
type LocalDaemonUnreachableError struct {
	PID               int
	Address           string
	DataDir           string
	WebOrigin         string
	VerifiedProcess   bool
	ManagedExternally bool
	Profile           string
	ProfileAutostart  bool
	autoStarted       bool
	cause             error
}

func (e *LocalDaemonUnreachableError) Error() string {
	return strings.TrimSuffix(e.Summary()+". "+e.RecoveryAdvice(), ". ")
}

// Summary describes the selected process and probe failure.
func (e *LocalDaemonUnreachableError) Summary() string {
	return fmt.Sprintf("daemon pid %d is running at %s but is unreachable: %s", e.PID, e.Address, strings.Replace(e.reason(e.cause), `Get "`+UnixBase+`/`, `Get "/`, 1))
}

// Reason describes the probe failure and where to find its logs.
func (e *LocalDaemonUnreachableError) Reason() string {
	cause := e.cause
	if op, ok := errors.AsType[*net.OpError](cause); ok {
		cause = op.Err
	} else if request, ok := errors.AsType[*url.Error](cause); ok {
		cause = request.Err
	}
	return e.reason(cause)
}

func (e *LocalDaemonUnreachableError) reason(cause error) string {
	return fmt.Sprintf("%v. Check for logs at %q if it exists", cause, filepath.Join(e.DataDir, "daemon.log"))
}

// RecoveryAdvice describes actions appropriate for the selected process.
func (e *LocalDaemonUnreachableError) RecoveryAdvice() string {
	message := e.profilingAdvice()
	if e.ManagedExternally {
		if e.VerifiedProcess && goruntime.GOOS != "windows" {
			message += fmt.Sprintf("Wait during startup or migration. If the daemon is stuck, recheck the PID and endpoint before stopping it. Use kill -QUIT %d to dump goroutines to standard error and stop it. ", e.PID)
		}
		return message + "Restart it through its service manager if it has one, or with the original options and environment"
	}
	if !e.VerifiedProcess {
		return message + "Inspect the selected process and its credentials; do not switch databases"
	}
	message += "Wait during startup or migration. If the daemon is stuck, recheck the PID and endpoint before stopping it. "
	if goruntime.GOOS != "windows" {
		message += fmt.Sprintf("Use kill -QUIT %d to dump goroutines to standard error and stop it. ", e.PID)
	}
	switch {
	case e.Profile != "" && e.ProfileAutostart:
		if goruntime.GOOS == "windows" {
			return message + "Then run in PowerShell kata --daemon '" + strings.ReplaceAll(e.Profile, "'", "''") + "' daemon recover"
		}
		return message + "Then run kata --daemon " + shellquote.Quote(e.Profile) + " daemon recover"
	case e.autoStarted:
		return message + "Then rerun the original command or any command that autostarts the daemon. daemon status, daemon diagnose, and health only inspect"
	default:
		return message + "Then start it again the way you originally started it (same options and environment)"
	}
}

func (e *LocalDaemonUnreachableError) profilingAdvice() string {
	if e.WebOrigin != "" {
		return "Try to save goroutine stacks from " + e.WebOrigin + "/debug/pprof/goroutine?debug=2 without a token. If authentication is required, send the token in an Authorization: Bearer header only to an independently verified endpoint, such as the owner-only Unix socket. "
	}
	return ""
}

func (e *LocalDaemonUnreachableError) Unwrap() error {
	return e.cause
}

// Is reports whether the probe failed.
func (e *LocalDaemonUnreachableError) Is(target error) bool {
	return target == ErrLocalDaemonUnreachable
}

// liveDaemon is one runtime record that answered /api/v1/ping: the record
// itself, the URL callers should dial, the socket path for unix endpoints,
// and the identity the daemon reported. It is the single definition of "a
// daemon worth talking to" so discovery call sites can filter one scan.
type liveDaemon struct {
	Record     kitdaemon.RuntimeRecord
	BaseURL    string
	UnixSocket string
	Info       PingInfo
}

type runtimeRecordReader func(string) ([]kitdaemon.RuntimeRecord, error)

type liveDaemonScanner func(context.Context, string) iter.Seq2[liveDaemon, error]

func listRuntimeRecords(dir string) ([]kitdaemon.RuntimeRecord, error) {
	return (kitdaemon.RuntimeStore{Dir: dir}).List()
}

// liveDaemons scans the namespace's runtime records lazily. A successful
// result contains a live daemon; an error result preserves store, context, or
// unreachable-endpoint failures for callers that must distinguish them from
// an empty store. Laziness is load bearing: Discover runs on every CLI
// invocation and must stop after the first live record.
func liveDaemons(ctx context.Context, dataDir string) iter.Seq2[liveDaemon, error] {
	return liveDaemonsUsing(ctx, dataDir, listRuntimeRecords, probeAddressWithError)
}

// liveDaemonsReadOnly scans runtime records without creating or repairing
// their directory. Diagnostics use this path so inspection cannot change
// runtime state.
func liveDaemonsReadOnly(ctx context.Context, dataDir string) iter.Seq2[liveDaemon, error] {
	return liveDaemonsUsing(ctx, dataDir, readRuntimeRecords, probeAddressReadOnly)
}

func liveDaemonsUsing(ctx context.Context, dataDir string, readRecords runtimeRecordReader, probe func(context.Context, string) (string, PingInfo, error)) iter.Seq2[liveDaemon, error] {
	return func(yield func(liveDaemon, error) bool) {
		recs, err := readRecords(dataDir)
		if err != nil {
			yield(liveDaemon{}, err)
			return
		}
		for _, r := range recs {
			if !daemonruntime.RuntimeRecordWorthProbing(r) {
				continue
			}
			ep := r.Endpoint()
			address := ep.ConfigAddress()
			url, info, probeErr := probe(ctx, address)
			if probeErr != nil {
				if err := ctx.Err(); errors.Is(err, context.Canceled) {
					yield(liveDaemon{}, err)
					return
				}
				if !yield(liveDaemon{}, NewLocalDaemonUnreachable(dataDir, r, probeErr)) {
					return
				}
				if ctx.Err() != nil {
					return
				}
				continue
			}
			// A reused PID can keep an old record alive after another daemon
			// takes over its endpoint. The responding daemon is not this record's
			// process; keep scanning for its matching record. Do not delete the
			// PID-named file: startup may have replaced it during the probe.
			// A PID-less ping is accepted only for a record whose identity was
			// verified; an unverifiable record must report its own PID.
			if info.PID != r.PID && (info.PID != 0 || !daemonruntime.RuntimeProcessAlive(r)) {
				continue
			}
			candidate := liveDaemon{Record: r, BaseURL: url, Info: info}
			if ep.IsUnix() {
				candidate.UnixSocket = ep.Address
			}
			if !yield(candidate, nil) {
				return
			}
		}
	}
}

// NewLocalDaemonUnreachable retains the selected runtime and failed probe.
func NewLocalDaemonUnreachable(dataDir string, r kitdaemon.RuntimeRecord, cause error) *LocalDaemonUnreachableError {
	enabled, _, err := config.ReadAutostartEnabled()
	origin := ""
	if web, err := DiscoverWebRuntime(r); err == nil {
		origin = web.Origin
	}
	return &LocalDaemonUnreachableError{
		PID: r.PID, Address: r.Endpoint().ConfigAddress(), DataDir: dataDir,
		WebOrigin:         origin,
		VerifiedProcess:   daemonruntime.RuntimeProcessAlive(r),
		ManagedExternally: err == nil && !enabled,
		autoStarted:       r.Metadata[daemonruntime.RuntimeAutoStartKey] == "1",
		cause:             cause,
	}
}

// Discover scans the namespace's runtime files and returns the base URL of
// the first daemon that passes /api/v1/ping. The bool is false when no live
// runtime record exists. A live process whose endpoint cannot be reached
// returns ErrLocalDaemonUnreachable so callers do not mistake a permission or
// transport failure for an absent daemon.
func Discover(ctx context.Context, dataDir string) (string, bool, error) {
	return discoverUsing(ctx, dataDir, liveDaemons)
}

func discoverUsing(ctx context.Context, dataDir string, scan liveDaemonScanner) (string, bool, error) {
	var unreachable error
	for candidate, err := range scan(ctx, dataDir) {
		if err == nil {
			return candidate.BaseURL, true, nil
		}
		if errors.Is(err, ErrLocalDaemonUnreachable) {
			if unreachable == nil {
				unreachable = err
			}
			continue
		}
		return "", false, err
	}
	return "", false, unreachable
}

func probeAddress(ctx context.Context, address string) (string, PingInfo, bool) {
	url, info, err := probeAddressWithError(ctx, address)
	return url, info, err == nil
}

func probeAddressWithError(ctx context.Context, address string) (string, PingInfo, error) {
	client, base := LocalHTTPClient(address)
	info, err := Probe(ctx, client, base)
	if err != nil {
		return "", PingInfo{}, err
	}
	return base, info, nil
}

// Diagnostic discovery must inspect the recorded endpoint without following
// redirects. Ordinary discovery keeps its existing redirect behavior.
func probeAddressReadOnly(ctx context.Context, address string) (string, PingInfo, error) {
	client, base := LocalHTTPClient(address)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	info, err := Probe(ctx, client, base)
	return base, info, err
}

// LocalHTTPClient returns a short-timeout client and request base for a local
// daemon runtime address: a `unix://` socket path or a plain host:port.
func LocalHTTPClient(address string) (*http.Client, string) {
	if path, ok := strings.CutPrefix(address, "unix://"); ok {
		transport := UnixTransport(path)
		transport.DisableKeepAlives = true
		return &http.Client{Transport: transport, Timeout: 1 * time.Second}, UnixBase
	}
	return &http.Client{Timeout: 1 * time.Second}, "http://" + address
}

// Ping is true when GET base+/api/v1/ping returns 200.
func Ping(ctx context.Context, client *http.Client, base string) bool {
	_, err := Probe(ctx, client, base)
	return err == nil
}

// Probe returns the daemon identity from GET base+/api/v1/ping.
func Probe(ctx context.Context, client *http.Client, base string) (PingInfo, error) {
	apiClient, err := generated.NewDefaultClient(base, runtime.WithHTTPClient(probeRequestDoer{client}))
	if err != nil {
		return PingInfo{}, err
	}
	resp, err := apiClient.PingWithResponse(ctx)
	if resp == nil {
		return PingInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return PingInfo{}, fmt.Errorf("daemon ping returned %d", resp.StatusCode)
	}
	if err != nil {
		return PingInfo{}, fmt.Errorf("decode daemon ping: %w", err)
	}
	info := PingInfo{OK: resp.JSON200.Ok, Service: resp.JSON200.Service, Version: resp.JSON200.Version}
	if resp.JSON200.Pid != nil {
		info.PID = int(*resp.JSON200.Pid)
	}

	if !info.OK {
		return PingInfo{}, errors.New("daemon ping returned ok=false")
	}
	return info, nil
}

// UnixTransport builds a *http.Transport whose DialContext talks to the
// named Unix socket. Used by both the discovery probe and NewHTTPClient.
func UnixTransport(path string) *http.Transport {
	return &http.Transport{
		IdleConnTimeout: 90 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}
}

// SSEHandshakeTimeout caps how long NewStreamingClient waits for response
// headers. Wired onto the transport so SSE body reads stay unbounded; only
// a stalled handshake is bounded.
const SSEHandshakeTimeout = 10 * time.Second

// Opts shapes both NewHTTPClient and NewStreamingClient. ResponseHeaderTimeout
// is non-zero only for SSE clients.
type Opts struct {
	FederationSigning     *signingpolicy.Source
	Timeout               time.Duration
	ResponseHeaderTimeout time.Duration
	AllowInsecure         bool
	// WorkspaceStart is retained for URL-only compatibility callers that have
	// not yet migrated to ResolvedDaemon. It scopes the temporary active-daemon
	// credential lookup and must not be used by resolved construction.
	// Deprecated: resolve the daemon and call NewHTTPClientForResolved.
	WorkspaceStart string
	// DaemonName is retained for URL-only compatibility callers that discard a
	// named daemon's provenance before client construction.
	// Deprecated: resolve the daemon and call NewHTTPClientForResolved.
	DaemonName string
}

// TargetAuth is explicit per-target bearer configuration. It is used by
// interactive clients that switch between multiple daemon endpoints in one
// process and therefore cannot rely on the package-global auth resolution
// path.
type TargetAuth struct {
	Token               string
	AllowInsecure       bool
	TrustPrivateNetwork bool
}

// NewHTTPClient returns an *http.Client for a URL-only compatibility caller.
// DaemonName and WorkspaceStart temporarily recover catalog credentials for
// callers that still discard source provenance. Callers that resolved their
// daemon through this package should use NewHTTPClientForResolved, which
// consumes the selected token and transport policy without re-reading config.
func NewHTTPClient(ctx context.Context, baseURL string, opts Opts) (*http.Client, error) {
	if opts.DaemonName != "" {
		target, err := namedDaemonTargetForBaseURL(opts.DaemonName, baseURL)
		if err != nil {
			return nil, err
		}
		if strings.TrimRight(baseURL, "/") != target.BaseURL {
			return nil, fmt.Errorf("daemon %q resolved to %s, not %s",
				target.Name, target.BaseURL, strings.TrimRight(baseURL, "/"))
		}
		if !target.Local {
			auth := resolveAuthConfig()
			if token := authTokenEnvOverride(); token != "" {
				return NewHTTPClientForTarget(ctx, baseURL,
					TargetAuth{
						Token:               token,
						AllowInsecure:       target.AllowInsecure,
						TrustPrivateNetwork: auth.TrustPrivateNetwork,
					}, opts)
			}
			return NewHTTPClientForTarget(ctx, baseURL,
				TargetAuth{
					Token:               target.Token,
					AllowInsecure:       target.AllowInsecure,
					TrustPrivateNetwork: auth.TrustPrivateNetwork,
				}, opts)
		}
		if target.Token != "" {
			return NewHTTPClientWithBearer(ctx, baseURL, target.Token, opts)
		}
		auth := resolveAuthConfig()
		return newHTTPClientWithAuth(ctx, baseURL, auth, opts)
	}
	if auth, ok, err := activeRemoteTargetAuthForBaseURL(ctx, baseURL, opts.WorkspaceStart); err != nil {
		return nil, err
	} else if ok {
		return NewHTTPClientForTarget(ctx, baseURL, auth, opts)
	}
	auth := resolveAuthConfig()
	return newHTTPClientWithAuth(ctx, baseURL, auth, opts)
}

// NewHTTPClientWithBearer returns an HTTP client bound to baseURL with an
// explicit bearer token. Empty token preserves the plain no-auth transport,
// but the target is still validated before the client is returned.
// TrustPrivateNetwork is still resolved from config so private-network
// federation callers honour the operator opt-in even when supplying their
// own token.
func NewHTTPClientWithBearer(ctx context.Context, baseURL, token string, opts Opts) (*http.Client, error) {
	auth := resolveAuthConfig()
	auth.Token = token
	auth.CredentialError = nil // This caller selected its own credential source.
	return newHTTPClientWithAuth(ctx, baseURL, auth, opts)
}

// NewHTTPClientForTarget returns an HTTP client for a fully-resolved daemon
// target. Unlike NewHTTPClient and NewHTTPClientWithBearer, it does not read
// global auth config; the supplied TargetAuth is the complete bearer policy
// for this client.
func NewHTTPClientForTarget(ctx context.Context, baseURL string, auth TargetAuth, opts Opts) (*http.Client, error) {
	c, err := newHTTPClientWithoutAuth(ctx, baseURL, opts)
	if err != nil {
		return nil, err
	}
	rt, err := authBearerTransport(c.Transport, auth.Token, baseURL,
		auth.TrustPrivateNetwork, auth.AllowInsecure)
	if err != nil {
		return nil, err
	}
	c.Transport = rt
	return c, nil
}

// NewHTTPClientForResolved constructs a client from an already-resolved
// daemon. The endpoint, token, and target policy are consumed as supplied;
// construction does not re-read remote configuration, catalog credentials,
// or global authentication policy.
func NewHTTPClientForResolved(ctx context.Context, d ResolvedDaemon, opts Opts) (*http.Client, error) {
	if d.credentialError != nil {
		return nil, d.credentialError
	}
	if d.BaseURL == "" {
		return nil, errors.New("resolved daemon has no base URL")
	}
	if d.UnixSocket != "" {
		c, err := newUnixHTTPClient(d.UnixSocket, d.Token, d.BaseURL, d.TrustPrivateNetwork, d.AllowInsecure, opts)
		if err == nil && d.LocalProfile != nil {
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
		return c, err
	}
	if d.LocalProfile != nil || d.Direct {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("http.DefaultTransport is not *http.Transport")
		}
		transport := base.Clone()
		transport.Proxy = nil
		transport.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
		rt, err := authBearerTransport(transport, d.Token, d.BaseURL, d.TrustPrivateNetwork, d.AllowInsecure)
		if err != nil {
			return nil, err
		}
		return &http.Client{Transport: rt, Timeout: opts.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
	}
	return NewHTTPClientForTarget(ctx, d.BaseURL, TargetAuth{
		Token:               d.Token,
		AllowInsecure:       d.AllowInsecure,
		TrustPrivateNetwork: d.TrustPrivateNetwork,
	}, opts)
}

func newHTTPClientWithAuth(ctx context.Context, baseURL string, auth config.AuthConfig, opts Opts) (*http.Client, error) {
	if auth.CredentialError != nil {
		return nil, auth.CredentialError
	}
	c, err := newHTTPClientWithoutAuth(ctx, baseURL, opts)
	if err != nil {
		return nil, err
	}
	allowInsecure := opts.AllowInsecure || remoteAllowInsecureForBaseURL(ctx, baseURL, opts.WorkspaceStart)
	rt, err := authBearerTransport(c.Transport, auth.Token, baseURL,
		auth.TrustPrivateNetwork, allowInsecure)
	if err != nil {
		return nil, err
	}
	c.Transport = rt
	return c, nil
}

func newHTTPClientWithoutAuth(ctx context.Context, baseURL string, opts Opts) (*http.Client, error) {
	if !strings.HasPrefix(baseURL, UnixBase) {
		return tcpClient(baseURL, opts)
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return nil, err
	}
	for candidate, err := range liveDaemons(ctx, ns.DataDir) {
		if err != nil {
			if errors.Is(err, ErrLocalDaemonUnreachable) {
				continue
			}
			return nil, err
		}
		if candidate.UnixSocket == "" {
			continue
		}
		return unixClient(candidate.UnixSocket, opts), nil
	}
	return nil, errors.New("no unix-socket daemon found")
}

func tcpClient(baseURL string, opts Opts) (*http.Client, error) {
	c := &http.Client{Transport: httpurl.TransportFor(baseURL), Timeout: httpurl.TimeoutFor(baseURL, opts.Timeout)}
	if opts.ResponseHeaderTimeout == 0 {
		return c, nil
	}
	// Clone the selected transport instead of building a bare *http.Transport
	// so we keep ProxyFromEnvironment, dial timeouts, TLS handshake timeout,
	// and HTTP/2 negotiation. Streaming clients have no overall Client.Timeout,
	// so a missing default could let DNS/TCP/TLS phases hang indefinitely
	// before ResponseHeaderTimeout could fire.
	t, ok := c.Transport.(*http.Transport)
	if !ok {
		return nil, errors.New("HTTP transport is not *http.Transport")
	}
	clone := t.Clone()
	clone.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
	c.Transport = clone
	return c, nil
}

// UnixSocketPath returns the socket path named by a unix:// endpoint. ok is
// false for any other endpoint. The path must be absolute so the endpoint
// never depends on the caller's working directory.
func UnixSocketPath(endpoint string) (path string, ok bool, err error) {
	path, ok = strings.CutPrefix(endpoint, "unix://")
	if !ok {
		return "", false, nil
	}
	if !filepath.IsAbs(path) {
		return "", true, fmt.Errorf("unix endpoint %q must name an absolute socket path", endpoint)
	}
	return path, true, nil
}

// NewHTTPClientForUnixSocket returns a client that dials socket and sends
// token as bearer auth when it is non-empty. Requests use UnixBase as their
// base URL.
func NewHTTPClientForUnixSocket(socket, token string, opts Opts) (*http.Client, error) {
	return newUnixHTTPClient(socket, token, UnixBase, false, false, opts)
}

func newUnixHTTPClient(
	socket, token, baseURL string, trustPrivateNetwork, allowInsecure bool, opts Opts,
) (*http.Client, error) {
	c := unixClient(socket, opts)
	rt, err := authBearerTransport(c.Transport, token, baseURL, trustPrivateNetwork, allowInsecure)
	if err != nil {
		return nil, err
	}
	c.Transport = rt
	return c, nil
}

// unixClient builds a client whose transport dials the named socket.
func unixClient(socket string, opts Opts) *http.Client {
	t := UnixTransport(socket)
	if opts.ResponseHeaderTimeout > 0 {
		t.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
	}
	return &http.Client{Transport: t, Timeout: opts.Timeout}
}

// probeRequestDoer preserves the transport selected by daemon discovery.
type probeRequestDoer struct{ client *http.Client }

func (d probeRequestDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	req = req.Clone(ctx)
	SetRequestBudget(req, d.client.Timeout)
	return d.client.Do(req) //nolint:gosec // G704: generated probe routes use the daemon selected by local discovery.
}

// SetRequestBudget advertises the shorter of the request deadline and a positive client timeout.
func SetRequestBudget(req *http.Request, budget time.Duration) {
	if deadline, ok := req.Context().Deadline(); ok {
		if remaining := time.Until(deadline); budget <= 0 || remaining < budget {
			budget = remaining
		}
	}
	if budget > 0 && req.Header.Get(api.RequestTimeoutHeader) == "" {
		req.Header.Set(api.RequestTimeoutHeader, strconv.FormatInt(max(budget.Milliseconds(), 1), 10))
	}
}
