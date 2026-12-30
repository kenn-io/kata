package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/httpurl"

	"go.kenn.io/kata/internal/config"
)

// remoteServerEnvVar is the environment variable that names a kata
// daemon URL. When set, it takes precedence over .kata.local.toml.
const remoteServerEnvVar = "KATA_SERVER"

// allowInsecureEnvVar opts out of the plain-http guard for KATA_SERVER.
// Truthy values: "1", "true". Has no effect on .kata.local.toml; the
// equivalent there is `[server].allow_insecure = true`.
const allowInsecureEnvVar = "KATA_ALLOW_INSECURE"

// activeRemoteTarget retains the active catalog entry's exact transport.
type activeRemoteTarget struct {
	entry    config.CatalogDaemonConfig
	resolved ResolvedDaemon
}

// ErrRemoteUnavailable wraps probe failures against an explicitly
// configured remote URL. Callers translate
// this into a daemon-unavailable CLI error; we keep the package free
// of CLI-layer types so this package stays importable from the TUI.
var ErrRemoteUnavailable = errors.New("kata server not responding")

// ErrNamedDaemonNotFound marks a --daemon/catalog selection that does not
// match any [[daemon]] entry in <KATA_HOME>/config.toml.
var ErrNamedDaemonNotFound = errors.New("named daemon not found")

type namedDaemonTarget struct {
	Transport     config.CatalogTransport
	Name          string
	Local         bool
	BaseURL       string
	Token         string
	AllowInsecure bool
}

// ResolveRemote selects and probes configured remote sources without
// resolving their credentials or auto-starting a local daemon. Callers that
// need credentials and provenance use ResolveRemoteDaemon.
func ResolveRemote(ctx context.Context, workspaceStart string) (string, bool, error) {
	return resolveRemoteEndpoint(ctx, workspaceStart)
}

// EnsureNamedRunning returns the base URL for a named daemon catalog entry,
// auto-starting local entries and probing remote entries. It is an explicit
// per-invocation selection and therefore ignores KATA_SERVER, .kata.local.toml,
// and active_daemon.
func EnsureNamedRunning(ctx context.Context, name string) (string, error) {
	resolved, err := EnsureResolvedNamed(ctx, name)
	if err != nil {
		return "", err
	}
	return resolved.BaseURL, nil
}

// NormalizeRemoteURL exposes kata's remote URL validation/canonicalization
// for TUI daemon-catalog entries. It returns scheme://host[:port] with path
// and query stripped, and applies the same allow_insecure semantics used by
// KATA_SERVER, .kata.local.toml, and active daemon-catalog entries.
func NormalizeRemoteURL(v string, allowInsecure bool) (string, error) {
	return normalizeRemoteURL(v, allowInsecure)
}

// NormalizeRemoteBaseURL applies remote transport policy while preserving a
// configured reverse-proxy path prefix.
func NormalizeRemoteBaseURL(v string, allowInsecure bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(v))
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("url must include host")
	}
	if err := requireSecureOrPrivate(u, allowInsecure); err != nil {
		return "", err
	}
	return httpurl.CanonicalHTTPBaseURL(u.String())
}

// RemoteAllowInsecureForBaseURL reports whether the configured remote source
// for workspaceStart explicitly opted baseURL into plaintext HTTP.
//
// Deprecated: string-matching a base URL cannot distinguish two sources that
// normalize to the same origin. Resolve through EnsureResolvedInWorkspace and
// read ResolvedDaemon.AllowInsecure instead. Retained while compatibility CLI
// lifecycle and federation callers still construct clients from base URLs
// alone.
func RemoteAllowInsecureForBaseURL(ctx context.Context, baseURL, workspaceStart string) bool {
	return remoteAllowInsecureForBaseURL(ctx, baseURL, workspaceStart)
}

// resolveRemote checks the opt-in remote sources, in order:
//
//  1. KATA_SERVER env (highest precedence)
//  2. .kata.local.toml [server].url or [server].daemon walked up from workspaceStart
//     (CWD when workspaceStart is empty)
//  3. active_daemon in <KATA_HOME>/config.toml when it names a remote
//     catalog entry
//
// If neither is set, returns ("", false, nil) and the caller falls
// through to local Discover/auto-start. If a URL is configured, the
// helper probes /api/v1/ping; on success it returns (url, true, nil),
// on failure it returns ("", false, ErrRemoteUnavailable wrapped with
// the URL and the source name) so the user sees which input is wrong.
//
// workspaceStart lets callers that target a specific workspace (via
// `--workspace`) anchor the .kata.local.toml walk there instead of
// CWD; otherwise running from outside the repo with `--workspace`
// would silently miss the workspace's local override.
func resolveRemote(ctx context.Context, workspaceStart string) (string, bool, error) {
	return resolveRemoteEndpoint(ctx, workspaceStart)
}

func resolveRemoteDaemon(ctx context.Context, workspaceStart string) (ResolvedDaemon, bool, error) {
	return resolveRemoteSelection(ctx, workspaceStart, remoteWithCredentials)
}

type remoteResolutionMode int

const (
	remoteEndpointOnly remoteResolutionMode = iota
	remoteWithCredentials
	remoteRequestTarget
)

func resolveRemoteSelection(
	ctx context.Context, workspaceStart string, mode remoteResolutionMode,
) (ResolvedDaemon, bool, error) {
	if value := os.Getenv(remoteServerEnvVar); value != "" {
		allowInsecure := envAllowInsecure()
		resolved, err := configuredEndpoint(DaemonSourceServerEnv, "", value, allowInsecure)
		if err != nil {
			return ResolvedDaemon{}, false,
				fmt.Errorf("KATA_SERVER %q: %w", remoteURLForError(value), err)
		}
		if mode != remoteRequestTarget && !probeConfigured(ctx, resolved) {
			return ResolvedDaemon{}, false,
				fmt.Errorf("%w: %s (KATA_SERVER)", ErrRemoteUnavailable, resolved.Address)
		}
		if mode != remoteEndpointOnly {
			resolved = resolved.withGlobalAuth()
		}
		return resolved, true, nil
	}

	root, path, ok, err := config.FindLocalConfig(ctx, workspaceStart)
	if err != nil {
		return ResolvedDaemon{}, false, err
	}
	if !ok {
		return resolveActiveRemoteSelection(ctx, mode)
	}
	cfg, err := config.ReadLocalConfig(root)
	if err != nil {
		if errors.Is(err, config.ErrLocalConfigMissing) {
			return ResolvedDaemon{}, false, nil
		}
		return ResolvedDaemon{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	if cfg.Server.Daemon != "" {
		selection, err := InspectSelection(ctx, workspaceStart, "")
		if err != nil {
			return ResolvedDaemon{}, false, err
		}
		resolved := selection.Resolved
		if !resolved.ConfiguredRemote() {
			return ResolvedDaemon{}, false, nil
		}
		if mode == remoteEndpointOnly {
			selection.credentialErr = nil
		}
		return bringUpSelection(ctx, selection, workspaceStart, mode != remoteRequestTarget, liveDiscovery{scan: liveDaemons, verify: verifyLocalProfileInstance})
	}
	if cfg.Server.URL == "" {
		return resolveActiveRemoteSelection(ctx, mode)
	}
	resolved, err := configuredEndpoint(DaemonSourceLocalConfig, "", cfg.Server.URL, cfg.Server.AllowInsecure)
	if err != nil {
		return ResolvedDaemon{}, false,
			fmt.Errorf("%s server.url %q: %w", path, remoteURLForError(cfg.Server.URL), err)
	}
	resolved.SourcePath = path
	if mode != remoteRequestTarget && !probeConfigured(ctx, resolved) {
		return ResolvedDaemon{}, false,
			fmt.Errorf("%w: %s (%s)", ErrRemoteUnavailable, resolved.Address, path)
	}
	if mode != remoteEndpointOnly {
		resolved = resolved.withGlobalAuth()
	}
	return resolved, true, nil
}

func resolveActiveRemoteSelection(
	ctx context.Context, mode remoteResolutionMode,
) (ResolvedDaemon, bool, error) {
	target, ok, err := catalogRemoteFromConfig("")
	if err != nil || !ok {
		return ResolvedDaemon{}, false, err
	}
	token := target.entry.Token
	if mode != remoteEndpointOnly {
		token, err = catalogClientToken(target.entry)
		if err != nil {
			return ResolvedDaemon{}, false, err
		}
	}
	resolved := target.resolved
	if mode != remoteRequestTarget && !probeConfigured(ctx, resolved) {
		return ResolvedDaemon{}, false, fmt.Errorf("%w: %s (%s active_daemon %q)",
			ErrRemoteUnavailable, resolved.Address, daemonConfigSource(), target.entry.Name)
	}
	if mode != remoteEndpointOnly {
		resolved = resolved.withRemoteTargetAuth(token, target.entry.AllowInsecure)
	}
	return resolved, true, nil
}

func resolveRemoteEndpoint(ctx context.Context, workspaceStart string) (string, bool, error) {
	resolved, ok, err := resolveRemoteSelection(ctx, workspaceStart, remoteEndpointOnly)
	return resolved.BaseURL, ok, err
}

// namedDaemonTargetForBaseURL is the compatibility bridge for callers that
// resolved a named daemon but retained only its URL. It does not probe or
// start a daemon; the mismatch check in NewHTTPClient rejects changed catalog
// provenance.
// Deprecated: use EnsureResolvedNamed and NewHTTPClientForResolved.
func namedDaemonTargetForBaseURL(name, baseURL string) (namedDaemonTarget, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return namedDaemonTarget{}, fmt.Errorf("%w: empty name", ErrNamedDaemonNotFound)
	}
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return namedDaemonTarget{}, err
	}
	d, ok := cfg.CatalogDaemon(name)
	if !ok {
		return namedDaemonTarget{}, fmt.Errorf("%w: %q", ErrNamedDaemonNotFound, name)
	}
	if d.Local {
		return namedDaemonTargetFromCatalog(d, strings.TrimRight(baseURL, "/"), true)
	}
	return namedDaemonTargetFromCatalog(d, "", false)
}

func namedDaemonTargetFromCatalog(
	daemon config.CatalogDaemonConfig,
	localBaseURL string,
	local bool,
) (namedDaemonTarget, error) {
	baseURL := localBaseURL
	if !local {
		var err error
		baseURL, err = normalizeRemoteURL(daemon.URL, daemon.AllowInsecure)
		if err != nil {
			return namedDaemonTarget{}, fmt.Errorf("%s daemon %q url %q: %w",
				daemonConfigSource(), daemon.Name, remoteURLForError(daemon.URL), err)
		}
	}
	token, err := catalogClientToken(daemon)
	if err != nil {
		return namedDaemonTarget{}, err
	}
	return namedDaemonTarget{
		Name:          daemon.Name,
		Local:         local,
		BaseURL:       baseURL,
		Token:         token,
		AllowInsecure: daemon.AllowInsecure,
		Transport:     daemon.Transport,
	}, nil
}

func catalogRemoteFromConfig(name string) (activeRemoteTarget, bool, error) {
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return activeRemoteTarget{}, false, err
	}
	source := DaemonSourceLocalConfig
	if name == "" {
		name = cfg.ActiveDaemon
		source = DaemonSourceActiveDaemon
	}
	entry, ok := cfg.CatalogDaemon(name)
	if !ok || entry.Local {
		return activeRemoteTarget{}, false, nil
	}
	resolved, err := configuredEndpoint(source, entry.Name, entry.URL, entry.AllowInsecure)
	if err != nil {
		return activeRemoteTarget{}, false,
			fmt.Errorf("%s daemon %q url %q: %w",
				daemonConfigSource(), entry.Name, remoteURLForError(entry.URL), err)
	}
	resolved.Transport = entry.Transport
	return activeRemoteTarget{entry: entry, resolved: resolved}, true, nil
}

// activeRemoteTargetAuthForBaseURL is the compatibility bridge for callers
// that retained only the selected active HTTP daemon's URL. The shared Unix
// request base cannot identify a socket or its credential. No endpoint is probed.
// Deprecated: use EnsureResolvedInWorkspace and NewHTTPClientForResolved.
func activeRemoteTargetAuthForBaseURL(ctx context.Context, baseURL, workspaceStart string) (TargetAuth, bool, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == UnixBase {
		return TargetAuth{}, false, nil
	}
	name, direct := workspaceTargetForBaseURL(ctx, baseURL, workspaceStart)
	if direct {
		return TargetAuth{}, false, nil
	}
	target, ok, err := catalogRemoteFromConfig(name)
	if err != nil || !ok {
		return TargetAuth{}, false, err
	}
	if target.resolved.BaseURL != baseURL {
		return TargetAuth{}, false, nil
	}
	token, err := catalogClientToken(target.entry)
	if err != nil {
		return TargetAuth{}, false, err
	}
	auth, err := config.ReadAuthConfigForPolicy()
	if err != nil {
		return TargetAuth{}, false, err
	}
	if override := authTokenEnvOverride(); override != "" {
		token = override
	}
	return TargetAuth{
		Transport:           target.entry.Transport,
		Token:               token,
		AllowInsecure:       target.entry.AllowInsecure,
		TrustPrivateNetwork: auth.TrustPrivateNetwork,
	}, true, nil
}

func globalAuthTokenOverrideSet() bool {
	return strings.TrimSpace(os.Getenv("KATA_AUTH_TOKEN")) != ""
}

// A direct URL has no catalog credentials. A workspace selector can name
// a different credential or certificate for the same origin as the default.
func workspaceTargetForBaseURL(ctx context.Context, baseURL, workspaceStart string) (name string, direct bool) {
	if v := os.Getenv(remoteServerEnvVar); v != "" {
		u, err := normalizeRemoteURL(v, envAllowInsecure())
		return "", err == nil && u == baseURL
	}
	// An unverifiable local config aborts resolution before a compatibility
	// client is built, so no match is safer than guessing at its contents.
	root, _, ok, findErr := config.FindLocalConfig(ctx, workspaceStart)
	if findErr != nil || !ok {
		return "", false
	}
	cfg, err := config.ReadLocalConfig(root)
	if err != nil || cfg == nil {
		return "", false
	}
	if cfg.Server.URL == "" {
		return cfg.Server.Daemon, false
	}
	u, err := normalizeRemoteURL(cfg.Server.URL, cfg.Server.AllowInsecure)
	return "", err == nil && u == baseURL
}

func daemonConfigSource() string {
	path, err := config.DaemonConfigPath()
	if err != nil {
		return "<KATA_HOME>/config.toml"
	}
	return path
}

// envAllowInsecure reports whether KATA_ALLOW_INSECURE is set to a
// truthy value. Accepts "1" and "true" (case-insensitive) with
// surrounding whitespace trimmed.
func envAllowInsecure() bool {
	v := strings.TrimSpace(os.Getenv(allowInsecureEnvVar))
	return v == "1" || strings.EqualFold(v, "true")
}

func remoteAllowInsecureForBaseURL(ctx context.Context, baseURL, workspaceStart string) bool {
	activeAllows := func() bool {
		target, ok, err := catalogRemoteFromConfig("")
		return err == nil && ok && target.resolved.BaseURL == baseURL && target.entry.AllowInsecure
	}
	if v := os.Getenv(remoteServerEnvVar); v != "" {
		allow := envAllowInsecure()
		u, err := normalizeRemoteURL(v, allow)
		return err == nil && u == baseURL && allow
	}
	root, _, ok, findErr := config.FindLocalConfig(ctx, workspaceStart)
	if findErr != nil {
		// Unverifiable provenance never grants a plaintext downgrade.
		return false
	}
	if !ok {
		return activeAllows()
	}
	cfg, err := config.ReadLocalConfig(root)
	if err != nil {
		return false
	}
	if cfg.Server.URL != "" {
		if !cfg.Server.AllowInsecure {
			return false
		}
		u, err := normalizeRemoteURL(cfg.Server.URL, true)
		return err == nil && u == baseURL
	}
	if cfg.Server.Daemon != "" {
		selection, err := InspectSelection(ctx, workspaceStart, "")
		return err == nil && selection.Resolved.ConfiguredRemote() && selection.Resolved.BaseURL == baseURL && selection.Resolved.AllowInsecure
	}
	return activeAllows()
}

// normalizeRemoteURL parses a value as an http(s) URL and returns the
// canonical scheme://host[:port] form (no path, no query). Empty path
// matches the daemon's expectation: callers append /api/v1/... themselves.
//
// Enforces a scheme guard: plain http is allowed only for private IP
// literals (loopback, RFC1918, CGNAT, link-local, ULA — the same set
// the daemon's listen-address validator accepts). Hostnames over plain
// http and public IPs over plain http are rejected unless allowInsecure
// is true. https URLs are unaffected.
func normalizeRemoteURL(v string, allowInsecure bool) (string, error) {
	u, err := url.Parse(v)
	if err != nil {
		return "", errors.New("invalid URL syntax")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("url must include host")
	}
	if err := requireSecureOrPrivate(u, allowInsecure); err != nil {
		return "", err
	}
	return httpurl.CanonicalHTTPOrigin(u.String())
}

// requireSecureOrPrivate returns nil when the URL is safe to dial over
// the given network posture. https is always safe; plain http is only
// safe for a private IP literal. allowInsecure short-circuits the check
// for users who know what they're doing (e.g. talking to an internal
// service over a hostname inside a private overlay).
func requireSecureOrPrivate(u *url.URL, allowInsecure bool) error {
	if u.Scheme == "https" || allowInsecure {
		return nil
	}
	host := u.Hostname()
	if err := daemonruntime.ValidateNonPublicAddress(net.JoinHostPort(host, "1")); err != nil {
		return fmt.Errorf("plain http to %q is not allowed: %w; use https or set allow_insecure on the selected [server] or [[daemon]] entry (KATA_ALLOW_INSECURE=1 for KATA_SERVER)", host, err)
	}
	return nil
}

func remoteURLForError(raw string) string {
	if _, unix, err := UnixSocketPath(raw); unix && err == nil {
		return raw
	}
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid-url>"
	}
	return (&url.URL{Scheme: strings.ToLower(parsed.Scheme), Host: parsed.Host}).String()
}

// probeRemote checks an explicitly configured remote using the normal
// non-streaming request budget. Connection refusal still fails immediately,
// while a black-holed or misconfigured remote can wait for the full default or
// operator-selected KATA_HTTP_TIMEOUT budget. Local runtime discovery keeps its
// separate one-second probe so auto-start remains responsive.
//
// Indirected through a package-level var so tests that exercise
// resolution paths past the probe (e.g. allow_insecure bypass) can
// stub the network call without dialing TEST-NET addresses.
var probeRemote = func(ctx context.Context, target ResolvedDaemon) bool {
	base := target.BaseURL
	timeout, _ := ParseHTTPTimeout(os.Getenv(HTTPTimeoutEnvVar), DefaultHTTPTimeout)
	client := &http.Client{Transport: httpurl.TransportFor(base), Timeout: httpurl.TimeoutFor(base, timeout)}
	if err := ConfigureOriginPinnedRedirects(client, base); err != nil {
		return false
	}
	if target.Transport.HasCertificate() {
		policy := config.BearerPolicy{CatalogTransport: target.Transport.Anonymous()}
		if err := policy.ConfigureClient(client, base, ""); err != nil {
			return false
		}
		defer client.CloseIdleConnections()
	}
	return Ping(ctx, client, base)
}
