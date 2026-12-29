package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/teammate/selection"
)

// DefaultHTTPTimeout is the per-request budget for non-streaming CLI calls.
// Override at runtime with KATA_HTTP_TIMEOUT (any time.ParseDuration string).
const DefaultHTTPTimeout = client.DefaultHTTPTimeout

// SSEHandshakeTimeout bounds response headers on streaming clients; var so
// tests can shorten it.
var SSEHandshakeTimeout = client.SSEHandshakeTimeout

// EnvHTTPTimeout reads KATA_HTTP_TIMEOUT, falling back to def on empty or
// unparseable input. Bulk imports against an FTS-indexed DB can take longer
// than the default per request, so this knob lets callers extend the budget
// without rebuilding the binary. A non-empty but unparseable value writes a
// warning to stderr — silently using the default would defeat the point of
// setting the env var ("KATA_HTTP_TIMEOUT=30" misses the unit and would
// otherwise look like the bump took effect).
func EnvHTTPTimeout(def time.Duration) time.Duration {
	v := os.Getenv(client.HTTPTimeoutEnvVar)
	d, err := client.ParseHTTPTimeout(v, def)
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"kata: ignoring invalid KATA_HTTP_TIMEOUT=%q (expected a Go duration like 30s or 2m); using default %s\n",
			v, def)
	}
	return d
}

// EnsureDaemonResolved selects a daemon, auto-starting a local one if none is
// found, and carries the source, credentials, and transport policy selected by
// that resolution. Client construction consumes this value without deriving
// policy again from its base URL.
//
// When --workspace points at a specific directory, that path anchors
// the .kata.local.toml walk so a workspace-local [server] override is
// honored even when the user is invoking kata from outside the repo.
//
// Configured remotes are not pinged before ordinary API requests. Discovery
// and health commands use DiscoverDaemonResolved when liveness is the result.
func EnsureDaemonResolved(ctx context.Context) (client.ResolvedDaemon, error) {
	if Flags.Daemon != "" {
		resolved, err := client.PrepareResolvedNamed(ctx, Flags.Daemon)
		if err != nil {
			return client.ResolvedDaemon{}, DaemonTargetError(err)
		}
		return resolved, nil
	}
	workspaceStart := WorkspaceStartForRemote()
	resolved, err := client.PrepareResolvedInWorkspace(ctx, workspaceStart)
	if err != nil {
		return client.ResolvedDaemon{}, DaemonTargetError(err)
	}
	return resolved, nil
}

// EnsureDaemonContext carries the exact target to legacy URL-only consumers.
func EnsureDaemonContext(ctx context.Context) (context.Context, string, error) {
	a, err := DialDaemon(ctx)
	if err != nil {
		return ctx, "", err
	}
	return a.Ctx, a.BaseURL, nil
}

// EnsureDaemon is the URL-only compatibility view used by command paths that
// have not moved to the resolved client constructors yet.
func EnsureDaemon(ctx context.Context) (string, error) {
	resolved, err := EnsureDaemonResolved(ctx)
	return resolved.BaseURL, err
}

// WorkspaceStartForRemote returns the absolute --workspace path when
// the flag is set, or "" to let .kata.local.toml discovery walk from
// CWD. Resolution errors fall through to CWD so a bad --workspace
// surfaces later as a clearer "workspace path" error rather than
// confusing remote-config resolution.
func WorkspaceStartForRemote() string {
	if Flags.Workspace == "" {
		return ""
	}
	abs, err := ResolveStartPath(Flags.Workspace)
	if err != nil {
		return ""
	}
	return abs
}

// DiscoverDaemonResolved selects the daemon health should inspect without
// auto-starting a local runtime. Resolution order matches EnsureDaemon so
// health doesn't disagree with ordinary CLI requests about the selected
// target:
//
//  1. BaseURLKey on the context (test injection).
//  2. --daemon named catalog entry.
//  3. Configured remote (KATA_SERVER env, .kata.local.toml [server].url,
//     or active_daemon). These remotes are selected without a
//     discovery-time probe. If the later request cannot reach the selected
//     remote, it reports a DaemonTransportError mapped to exit 7; discovery
//     never falls through to a local runtime. A named remote selected with
//     --daemon is still probed during discovery and can return
//     ErrRemoteUnavailable here.
//  4. Local Discover (runtime files).
//
// Returns a KindDaemonUnavail Error when no daemon is found or a named
// remote probe fails.
func DiscoverDaemonResolved(ctx context.Context) (client.ResolvedDaemon, error) {
	if v, ok := ctx.Value(client.BaseURLKey{}).(string); ok && v != "" {
		return client.EnsureResolvedInWorkspace(ctx, "")
	}
	resolved, found, err := client.DiscoverSelected(ctx, client.DiscoverRequest{
		WorkspaceStart: WorkspaceStartForRemote(),
		Name:           Flags.Daemon,
		ProbeRemote:    Flags.Daemon != "",
	})
	if err != nil || !found {
		if resolved.LocalProfile != nil && !errors.Is(err, client.ErrLocalDaemonUnreachable) {
			diagnosis, _, _ := DiagnoseDaemon(ctx, "")
			return resolved, DiagnosisError(diagnosis)
		}
		if err != nil {
			return resolved, DaemonTargetError(err)
		}
		return resolved, noDaemonRunningError(ctx)
	}
	return resolved, nil
}

// DiscoverDaemon is the URL-only compatibility view used by command paths
// that have not moved to the resolved client constructors yet.
func DiscoverDaemon(ctx context.Context) (string, error) {
	resolved, err := DiscoverDaemonResolved(ctx)
	return resolved.BaseURL, err
}

func noDaemonRunningError(ctx context.Context) error {
	return &Error{
		Message:  "no daemon running (" + StoppedHomeAdvice(ctx, "", "start one with `kata daemon start`") + ")",
		Kind:     KindDaemonUnavail,
		ExitCode: ExitDaemonUnavail,
	}
}

// DaemonTargetError turns a failure to select a daemon into a command error.
func DaemonTargetError(err error) error {
	code := ""
	switch {
	case errors.Is(err, client.ErrProfileStorageUnavailable):
		code = "missing_profile_storage"
	case errors.Is(err, client.ErrProfileIdentityMismatch):
		code = "wrong_database"
	case errors.Is(err, client.ErrProfileSchemaMismatch):
		code = "version_mismatch"
	}
	if code != "" {
		return &Error{Message: err.Error() + "; run kata daemon diagnose for the selected profile", Code: code, Kind: KindDaemonUnavail, ExitCode: ExitDaemonUnavail}
	}

	if errors.Is(err, client.ErrNamedDaemonNotFound) {
		return &Error{
			Message:  err.Error(),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	if errors.Is(err, client.ErrRemoteUnavailable) ||
		errors.Is(err, client.ErrLocalDaemonUnreachable) ||
		errors.Is(err, client.ErrDaemonManagedExternally) {
		message, hint, code := err.Error(), "", ""
		if advised, ok := errors.AsType[interface {
			error
			Summary() string
			RecoveryAdvice() string
		}](err); ok {
			message, hint = advised.Summary(), advised.RecoveryAdvice()
			if !errors.Is(err, client.ErrDaemonManagedExternally) {
				code = "local_unreachable"
			}
		}
		return &Error{
			Message:  message,
			Hint:     hint,
			Code:     code,
			Kind:     KindDaemonUnavail,
			ExitCode: ExitDaemonUnavail,
			Cause:    err,
		}
	}
	return err
}

// HTTPClientFor returns an *http.Client whose transport understands the
// unix-socket base URL emitted by EnsureDaemon. The TUI calls into
// client directly; this wrapper exists only because every existing
// CLI command site is already named for it.
func HTTPClientFor(ctx context.Context, baseURL string) (*http.Client, error) {
	if cached, ok := ctx.Value(resolvedDaemonHTTPClientKey{}).(cachedDaemonHTTPClient); ok && cached.baseURL == baseURL && cached.client != nil {
		// Return a shallow copy so callers that adjust Timeout, CheckRedirect,
		// or Transport wrappers still share the underlying connection pool
		// without mutating the cached client.
		copied := *cached.client
		return &copied, nil
	}
	return HTTPClientWithTimeout(ctx, baseURL, EnvHTTPTimeout(DefaultHTTPTimeout))
}

// HTTPClientWithTimeout builds an uncached daemon client with its own request
// budget, for a command whose daemon request may outlast the default.
func HTTPClientWithTimeout(ctx context.Context, baseURL string, timeout time.Duration) (*http.Client, error) {
	if resolved, ok := ctx.Value(ResolvedDaemonContextKey{}).(client.ResolvedDaemon); ok && resolved.BaseURL == baseURL {
		return resolvedHTTPClientWithTimeout(ctx, resolved, timeout)
	}
	workspaceStart := WorkspaceStartForRemote()
	hc, err := client.NewHTTPClient(ctx, baseURL, client.Opts{
		Timeout:        timeout,
		AllowInsecure:  client.RemoteAllowInsecureForBaseURL(ctx, baseURL, workspaceStart), //nolint:staticcheck // URL-only compatibility caller awaits resolved-target migration.
		WorkspaceStart: workspaceStart,
		DaemonName:     Flags.Daemon,
	})
	if err != nil {
		return nil, err
	}
	return RetryingDaemonHTTPClient(baseURL, hc, false)
}

// HTTPClientForResolved returns a client for a resolved daemon with the usual
// timeout.
func HTTPClientForResolved(ctx context.Context, resolved client.ResolvedDaemon) (*http.Client, error) {
	return resolvedHTTPClientWithTimeout(ctx, resolved, EnvHTTPTimeout(DefaultHTTPTimeout))
}

func resolvedHTTPClientWithTimeout(ctx context.Context, resolved client.ResolvedDaemon, timeout time.Duration) (*http.Client, error) {
	hc, err := client.NewHTTPClientForResolved(ctx, resolved, client.Opts{
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	return retryingResolvedDaemonHTTPClient(resolved, hc, false)
}

// LongRunningClientFor builds a variant with no overall Client.Timeout for
// commands whose response body is expected to stay open or whose request may
// legitimately take longer than the default CLI request budget.
func LongRunningClientFor(ctx context.Context, baseURL string) (*http.Client, error) {
	if resolved, ok := ctx.Value(ResolvedDaemonContextKey{}).(client.ResolvedDaemon); ok && resolved.BaseURL == baseURL {
		return LongRunningClientForResolved(ctx, resolved)
	}
	workspaceStart := WorkspaceStartForRemote()
	hc, err := client.NewHTTPClient(ctx, baseURL, client.Opts{
		AllowInsecure:  client.RemoteAllowInsecureForBaseURL(ctx, baseURL, workspaceStart), //nolint:staticcheck // URL-only compatibility caller awaits resolved-target migration.
		WorkspaceStart: workspaceStart,
		DaemonName:     Flags.Daemon,
	})
	if err != nil {
		return nil, err
	}
	return RetryingDaemonHTTPClient(baseURL, hc, false)
}

// LongRunningClientForResolved returns a client for requests that may take
// longer than the usual timeout.
func LongRunningClientForResolved(ctx context.Context, resolved client.ResolvedDaemon) (*http.Client, error) {
	hc, err := client.NewHTTPClientForResolved(ctx, resolved, client.Opts{})
	if err != nil {
		return nil, err
	}
	return retryingResolvedDaemonHTTPClient(resolved, hc, false)
}

// StreamingClientFor builds the SSE-friendly variant. Body cancellation comes
// from the request context.
func StreamingClientFor(ctx context.Context, baseURL string) (*http.Client, error) {
	if resolved, ok := ctx.Value(ResolvedDaemonContextKey{}).(client.ResolvedDaemon); ok && resolved.BaseURL == baseURL {
		return StreamingClientForResolved(ctx, resolved)
	}
	workspaceStart := WorkspaceStartForRemote()
	hc, err := client.NewHTTPClient(ctx, baseURL, client.Opts{
		ResponseHeaderTimeout: SSEHandshakeTimeout,
		AllowInsecure: client.RemoteAllowInsecureForBaseURL( //nolint:staticcheck // URL-only compatibility caller awaits resolved-target migration.
			ctx, baseURL, workspaceStart,
		),
		WorkspaceStart: workspaceStart,
		DaemonName:     Flags.Daemon,
	})
	if err != nil {
		return nil, err
	}
	return RetryingDaemonHTTPClient(baseURL, hc, true)
}

// StreamingClientForResolved returns a client for event streams.
func StreamingClientForResolved(ctx context.Context, resolved client.ResolvedDaemon) (*http.Client, error) {
	hc, err := client.NewHTTPClientForResolved(ctx, resolved, client.Opts{
		ResponseHeaderTimeout: SSEHandshakeTimeout,
	})
	if err != nil {
		return nil, err
	}
	return retryingResolvedDaemonHTTPClient(resolved, hc, true)
}

// RetryingDaemonHTTPClient makes hc mark daemon connection failures and retry
// while the daemon is busy.
func RetryingDaemonHTTPClient(baseURL string, hc *http.Client, stream bool) (*http.Client, error) {
	marked, err := MarkDaemonHTTPClient(baseURL, hc)
	if err != nil {
		return nil, err
	}
	return withBusyRetry(marked, stream), nil
}

func retryingResolvedDaemonHTTPClient(resolved client.ResolvedDaemon, hc *http.Client, stream bool) (*http.Client, error) {
	marked, err := markResolvedDaemonHTTPClient(resolved, hc)
	if err != nil {
		return nil, err
	}
	return withBusyRetry(marked, stream), nil
}

func withBusyRetry(marked *http.Client, stream bool) *http.Client {
	budget, _ := client.ParseHTTPTimeout(os.Getenv(client.HTTPTimeoutEnvVar), BusyRetryBudget)
	ConfigureBusy(marked, budget, stream)
	return marked
}

// DaemonTransportError is a failure to reach the selected daemon, or to read
// its answer.
type DaemonTransportError struct {
	SelectedOrigin      string
	UnixSocket          bool
	Method              string
	Phase               string
	PossiblyTransmitted bool
	Cause               error
}

func (e *DaemonTransportError) Error() string {
	subject := "selected daemon"
	if e.UnixSocket {
		subject = "local Unix-socket daemon"
	}
	if certificateErr, ok := errors.AsType[*tls.CertificateVerificationError](e.Cause); ok {
		return subject + ": " + certificateErr.Error()
	}
	if errors.Is(e.Cause, context.Canceled) {
		return subject + " request canceled"
	}
	if e.Timeout() {
		switch e.Phase {
		case "connect":
			return subject + " timed out while connecting"
		case "body":
			return subject + " timed out while reading response body"
		default:
			return subject + " timed out while reading response headers"
		}
	}
	switch e.Phase {
	case "connect":
		return subject + " is unavailable while connecting"
	case "body":
		return subject + " response was interrupted while reading response body"
	default:
		return subject + " connection closed before response headers arrived"
	}
}

func (e *DaemonTransportError) Unwrap() error { return e.Cause }

// Timeout reports whether the request ran out of time.
func (e *DaemonTransportError) Timeout() bool {
	if errors.Is(e.Cause, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(e.Cause, &netErr) && netErr != nil && netErr.Timeout()
}

// Temporary reports whether the request ran out of time.
func (e *DaemonTransportError) Temporary() bool {
	return e.Timeout()
}

// MutationOutcomeUnknown reports whether the daemon may have applied a write
// whose answer was lost.
func (e *DaemonTransportError) MutationOutcomeUnknown() bool {
	if !e.PossiblyTransmitted {
		return false
	}
	switch strings.ToUpper(e.Method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

type daemonRequestBudgetKey struct{}

// DaemonRequestBudget tracks how long one daemon request took and how far it
// got.
type DaemonRequestBudget struct {
	Ctx                 context.Context
	cancel              context.CancelFunc
	cancelOnce          sync.Once
	followingRedirect   atomic.Bool
	possiblyTransmitted atomic.Bool
	selectedOrigin      string
	unixSocket          bool
	originalMethod      string
}

func newDaemonRequestBudget(req *http.Request, timeout time.Duration, origin *url.URL) *DaemonRequestBudget {
	ctx := req.Context()
	cancel := func() {}
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout) //nolint:gosec // G118: daemonRequestBudget.stop owns cancellation after the response closes.
	}
	state := &DaemonRequestBudget{
		cancel:         cancel,
		selectedOrigin: origin.Scheme + "://" + origin.Host,
		unixSocket:     strings.EqualFold(origin.Hostname(), "kata.invalid"),
		originalMethod: req.Method,
	}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			// Sending can race cancellation once the connection is ready. Keep
			// this conservative boundary across redirects and transport retries.
			state.possiblyTransmitted.Store(true)
		},
	})
	state.Ctx = context.WithValue(ctx, daemonRequestBudgetKey{}, state)
	return state
}

func (s *DaemonRequestBudget) stop() {
	s.cancelOnce.Do(s.cancel)
}

// DaemonBudgetFromContext returns the budget of a request, or nil when it has
// none.
func DaemonBudgetFromContext(ctx context.Context) *DaemonRequestBudget {
	state, _ := ctx.Value(daemonRequestBudgetKey{}).(*DaemonRequestBudget)
	return state
}

func markResolvedDaemonHTTPClient(resolved client.ResolvedDaemon, hc *http.Client) (*http.Client, error) {
	return markDaemonHTTPClientWith(resolved.BaseURL, hc, func(transport *daemonErrorTransport) {
		transport.endpoint = SafeResolvedDaemonEndpoint(resolved)
		transport.unixSocket = resolved.UnixSocket != ""
	})
}

// MarkDaemonHTTPClient makes hc report daemon connection failures as
// DaemonTransportError.
// Only clients built for the selected daemon mark its dial failures. Hub
// clients and requests redirected to other origins retain their own errors.
func MarkDaemonHTTPClient(baseURL string, hc *http.Client) (*http.Client, error) {
	return markDaemonHTTPClientWith(baseURL, hc, nil)
}

// markDaemonHTTPClientWith lets the caller describe the dial endpoint before
// the contribution layer wraps the marked transport.
func markDaemonHTTPClientWith(baseURL string, hc *http.Client, describe func(*daemonErrorTransport)) (*http.Client, error) {
	origin, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	transport := hc.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	timeout := hc.Timeout
	hc.Timeout = 0
	marked := daemonErrorTransport{RoundTripper: transport, origin: origin, timeout: timeout}
	if describe != nil {
		describe(&marked)
	}
	hc.Transport = selection.WrapTransport(baseURL, marked)
	checkRedirect := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		var err error
		if checkRedirect != nil {
			err = checkRedirect(req, via)
		} else if len(via) >= 10 {
			err = errors.New("stopped after 10 redirects")
		}
		if err != nil || req.Response == nil || req.Response.Request == nil {
			return err
		}
		state := DaemonBudgetFromContext(req.Response.Request.Context())
		if state == nil {
			return nil
		}
		state.followingRedirect.Store(true)
		*req = *req.WithContext(state.Ctx)
		return nil
	}
	return hc, nil
}

type daemonErrorTransport struct {
	http.RoundTripper
	origin     *url.URL
	timeout    time.Duration
	endpoint   string
	unixSocket bool
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the
// wrapped transport.
func (t daemonErrorTransport) CloseIdleConnections() {
	if closer, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t daemonErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	state := DaemonBudgetFromContext(req.Context())
	if state == nil {
		state = newDaemonRequestBudget(req, t.timeout, t.origin)
		if t.endpoint != "" {
			state.selectedOrigin = t.endpoint
			state.unixSocket = t.unixSocket
		}
	}
	selected := req.URL.Scheme == t.origin.Scheme && req.URL.Host == t.origin.Host
	request := req.Clone(state.Ctx)
	if selected && request.Header.Get(api.RequestTimeoutHeader) == "" {
		if deadline, ok := state.Ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > 0 {
				request.Header.Set(api.RequestTimeoutHeader, strconv.FormatInt(max(remaining.Milliseconds(), 1), 10))
			}
		}
	}
	resp, err := t.RoundTripper.RoundTrip(request)
	if resp != nil && resp.Body != nil {
		resp.Body = &daemonResponseBody{ReadCloser: resp.Body, state: state, selected: selected}
	}
	if err == nil || !selected {
		if err != nil {
			state.stop()
		}
		return resp, err
	}
	state.stop()
	phase := "headers"
	possiblyTransmitted := state.possiblyTransmitted.Load()
	if !possiblyTransmitted {
		phase = "connect"
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		phase = "connect"
	}
	return resp, &DaemonTransportError{
		SelectedOrigin:      state.selectedOrigin,
		UnixSocket:          state.unixSocket,
		Method:              state.originalMethod,
		Phase:               phase,
		PossiblyTransmitted: possiblyTransmitted,
		Cause:               err,
	}
}

// Keep the request budget below net/http's Client.Timeout replacement path so
// generated response buffering retains selected-daemon provenance.
type daemonResponseBody struct {
	io.ReadCloser
	state    *DaemonRequestBudget
	selected bool
}

func (b *daemonResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == nil {
		return n, nil
	}
	if b.state.followingRedirect.Load() {
		return n, err
	}
	b.state.stop()
	if errors.Is(err, io.EOF) || !b.selected {
		return n, err
	}
	cause := &ResponseBodyReadError{err: err}
	return n, &DaemonTransportError{
		SelectedOrigin:      b.state.selectedOrigin,
		UnixSocket:          b.state.unixSocket,
		Method:              b.state.originalMethod,
		Phase:               "body",
		PossiblyTransmitted: true,
		Cause:               cause,
	}
}

func (b *daemonResponseBody) Close() error {
	err := b.ReadCloser.Close()
	if b.state.followingRedirect.CompareAndSwap(true, false) {
		return err
	}
	b.state.stop()
	return err
}

// ResolvedDaemonContextKey holds the client.ResolvedDaemon of a command.
type ResolvedDaemonContextKey struct{}
type resolvedDaemonHTTPClientKey struct{}

// PathFreeProjectContextKey marks a context whose project comes from a name,
// not from a folder.
type PathFreeProjectContextKey struct{}

type cachedDaemonHTTPClient struct {
	baseURL string
	client  *http.Client
}

// DaemonAPI is a resolved connection to one daemon: the base URL, the
// *http.Client configured for it, and the resolution provenance behind both.
//
// The ctx field is deliberate: a DaemonAPI is built inside a command's RunE
// and discarded when it returns, so it carries that invocation's context
// rather than making every call site thread it. Do not store one in a
// longer-lived struct or share it across goroutines.
//
// DialDaemon is LOCAL-DAEMON-ONLY. A federation hub is reached through HubAPI
// with a client built by the hub-specific constructors; the local daemon's
// token must never travel to a hub.
type DaemonAPI struct {
	Ctx      context.Context
	BaseURL  string
	Client   *http.Client
	Resolved client.ResolvedDaemon
}

// DialDaemon resolves the local daemon (auto-starting one if needed) and
// builds the standard request-budget client for it.
func DialDaemon(ctx context.Context) (DaemonAPI, error) {
	api, err := DialResolved(ctx, HTTPClientForResolved)
	if err != nil {
		return DaemonAPI{}, err
	}
	api.Ctx = context.WithValue(api.Ctx, resolvedDaemonHTTPClientKey{}, cachedDaemonHTTPClient{
		baseURL: api.BaseURL,
		client:  api.Client,
	})
	return api, nil
}

// hubForwardHTTPTimeout is the default budget for commands whose daemon
// request waits on a hub: bridge connect and disconnect, and replica rebind.
// The daemon's hub client allows up to 20 s per request, enough to move past a
// silent hub address; this adds response overhead.
const hubForwardHTTPTimeout = 25 * time.Second

// DialDaemonForHub is DialDaemon for a command whose request the daemon
// forwards to a hub.
func DialDaemonForHub(ctx context.Context) (DaemonAPI, error) {
	timeout := EnvHTTPTimeout(hubForwardHTTPTimeout)
	return DialResolved(ctx, func(ctx context.Context, resolved client.ResolvedDaemon) (*http.Client, error) {
		return resolvedHTTPClientWithTimeout(ctx, resolved, timeout)
	})
}

// DialResolved resolves the daemon and connects to it with the client that
// build returns.
func DialResolved(
	ctx context.Context,
	build func(context.Context, client.ResolvedDaemon) (*http.Client, error),
) (DaemonAPI, error) {
	resolved, err := EnsureDaemonResolved(ctx)
	if err != nil {
		return DaemonAPI{}, err
	}
	hc, err := build(ctx, resolved)
	if err != nil {
		return DaemonAPI{}, err
	}
	// Recorded here, not in EnsureDaemonResolved, so the use report carries only credentials this command sent.
	RecordCLIUseTarget(resolved)
	ctx = context.WithValue(ctx, ResolvedDaemonContextKey{}, resolved)
	return DaemonAPI{Ctx: ctx, BaseURL: resolved.BaseURL, Client: hc, Resolved: resolved}, nil
}

// DiscoverDaemonAPI is DialDaemon without auto-start, for probes where "no
// daemon running" is a meaningful answer.
func DiscoverDaemonAPI(ctx context.Context) (DaemonAPI, error) {
	resolved, err := DiscoverDaemonResolved(ctx)
	if err != nil {
		return DaemonAPI{}, err
	}
	hc, err := HTTPClientForResolved(ctx, resolved)
	if err != nil {
		return DaemonAPI{}, err
	}
	ctx = context.WithValue(ctx, ResolvedDaemonContextKey{}, resolved)
	ctx = context.WithValue(ctx, resolvedDaemonHTTPClientKey{}, cachedDaemonHTTPClient{
		baseURL: resolved.BaseURL,
		client:  hc,
	})
	return DaemonAPI{Ctx: ctx, BaseURL: resolved.BaseURL, Client: hc, Resolved: resolved}, nil
}

// HubAPI wraps an already-constructed federation hub client. It is a separate
// constructor on purpose: hub credentials are resolved by the hub-specific
// paths (resolveHubAdminAuth / federationEnrollHTTPClient) and must never come
// from local daemon resolution. Project resolution against a hub never falls
// back to sending client paths, even when the hub URL is loopback.
func HubAPI(ctx context.Context, hubBaseURL string, hc *http.Client) DaemonAPI {
	ctx = context.WithValue(ctx, PathFreeProjectContextKey{}, true)
	return DaemonAPI{Ctx: ctx, BaseURL: strings.TrimRight(hubBaseURL, "/"), Client: hc}
}

// EmitPassthrough prints a daemon response unchanged in JSON mode. The boolean
// reports whether it printed.
func EmitPassthrough(cmd *cobra.Command, bs []byte) ([]byte, bool, error) {
	if CurrentOutputMode() != OutputJSON {
		return bs, false, nil
	}
	var buf bytes.Buffer
	if err := EmitJSON(&buf, jsontext.Value(bs)); err != nil {
		return nil, false, err
	}
	if _, err := fmt.Fprint(cmd.OutOrStdout(), buf.String()); err != nil {
		return nil, false, err
	}
	return bs, true, nil
}

// ResolvedIssueRef captures everything a CLI command needs after parsing a
// user-supplied issue ref: the ref string to send to the daemon ({ref} path
// segment) and the project name the ref binds to. The project name is
// resolved separately into a numeric project ID before building URLs because
// the daemon's path params are still {project_id:int}.
//
// QualifiedID is only populated by callers that need a "<project>#<short_id>"
// display string (e.g. the destructive verbs whose X-Kata-Confirm header
// expects that exact form). It's resolved by the optional daemon lookup
// resolveQualified does, so most commands leave it empty.
type ResolvedIssueRef struct {
	// RefForAPI is the literal path component the daemon expects: either a
	// bare short_id ("abc4") or a full 26-char ULID.
	RefForAPI string
	// ProjectName is the project the ref binds to: a qualified ref
	// ("kata#abc4") overrides; a bare short_id / ULID inherits the
	// workspace's project name.
	ProjectName      string
	CurrentProjectID int64
	// QualifiedID is "<project_name>#<short_id>" for the resolved issue.
	// Populated by resolveIssueRefForCommandResolved (and its variants),
	// empty otherwise.
	QualifiedID string
	// ShortID is the issue's display short_id after a daemon-side resolve.
	// Populated by the same variants as QualifiedID; empty otherwise.
	ShortID string
}
