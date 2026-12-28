package httpd

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
)

const mcpPath = "/mcp"

// ListenerKind identifies which trust boundary accepted a request.
type ListenerKind string

const (
	// ListenerSocket preserves the owner-local Unix-socket browser-Origin ban.
	ListenerSocket ListenerKind = "socket"
	// ListenerFederation exposes only scoped native federation operations.
	ListenerFederation ListenerKind = "federation"
	// ListenerBrowser is a dedicated browser-facing TCP listener.
	ListenerBrowser ListenerKind = "browser"
	// ListenerSharedTCP serves both ordinary daemon clients and browsers.
	ListenerSharedTCP ListenerKind = "shared-tcp"
)

// ListenerPolicy applies transport-specific browser boundaries outside the
// shared route and authentication stack.
type ListenerPolicy struct {
	Kind                  ListenerKind
	Origin                string
	OriginStable          bool
	BackendAuthority      string
	AllowedHosts          []string
	RequireBrowserSession bool
	AllowLocalSession     bool
	WebAuthentication     string
	// MCP exempts the mounted /mcp endpoint, which owns its bearer and media
	// type checks, from the ordinary API guards. Server.HandlerFor sets it.
	MCP bool
}

// ApplyListenerPolicy wraps a shared handler for one listener.
func ApplyListenerPolicy(next http.Handler, policy ListenerPolicy) (http.Handler, error) {
	switch policy.Kind {
	case ListenerSocket:
		return withCSRFGuards(restrictLocalSession(next, policy), policy.MCP), nil
	case ListenerBrowser, ListenerSharedTCP:
		origin, err := url.Parse(policy.Origin)
		if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" {
			return nil, errors.New("browser listener policy requires an HTTP or HTTPS origin")
		}
		allowedHosts := make(map[string]struct{})
		addAllowedAuthority(allowedHosts, origin.Host)
		if policy.Kind == ListenerSharedTCP && policy.BackendAuthority != "" {
			backend, err := config.NormalizeWebHostAuthority(policy.BackendAuthority)
			if err != nil {
				return nil, errors.New("shared listener policy requires a valid backend authority")
			}
			addAllowedAuthority(allowedHosts, backend)
		}
		if policy.Kind == ListenerSharedTCP {
			for _, authority := range policy.AllowedHosts {
				host, err := config.NormalizeWebHostAuthority(authority)
				if err != nil {
					return nil, errors.New("shared listener policy requires valid allowed hosts")
				}
				addAllowedAuthority(allowedHosts, host)
			}
		}
		jsonHandler := requireJSONMutation(next, policy.MCP)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := allowedHosts[strings.ToLower(r.Host)]; !ok || r.Host == "" {
				api.WriteEnvelope(w, http.StatusBadRequest, "host_invalid", "Host header does not match listener authority")
				return
			}
			browser := isBrowserRequest(r)
			if policy.MCP && r.URL.Path == mcpPath {
				// Gateways are not browsers; only browser evidence needs the Origin check.
				browser = hasBrowserEvidence(r)
			} else if policy.Kind == ListenerBrowser && !ordinaryAPIBearerRequest(r) {
				browser = true
			}
			if browser {
				if IsMutation(r.Method) && !browserMutationOriginAllowed(r, policy.Origin) {
					api.WriteEnvelope(w, http.StatusForbidden, "origin_forbidden", "Origin header does not match browser origin")
					return
				}
			}
			if isLocalSessionRequest(r) && !directLoopbackSessionAllowed(r, policy) {
				http.NotFound(w, r)
				return
			}
			jsonHandler.ServeHTTP(w, r)
		}), nil
	default:
		return nil, errors.New("unknown listener policy")
	}
}

func restrictLocalSession(next http.Handler, policy ListenerPolicy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isLocalSessionRequest(r) && !directLoopbackSessionAllowed(r, policy) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLocalSessionRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/v1/ui/session/local"
}

func browserMutationOriginAllowed(r *http.Request, expectedOrigin string) bool {
	origin := r.Header.Get("Origin")
	if origin != "" {
		return origin == expectedOrigin
	}
	if !isLocalSessionRequest(r) {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site")
}

func directLoopbackSessionAllowed(r *http.Request, policy ListenerPolicy) bool {
	if !policy.AllowLocalSession {
		return false
	}
	return !requestHasForwardingHeaders(r) && requestPeerIsLoopback(r)
}

func requestHasForwardingHeaders(r *http.Request) bool {
	for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
		if _, present := r.Header[http.CanonicalHeaderKey(header)]; present {
			return true
		}
	}
	return false
}

func requestPeerIsLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func addAllowedAuthority(allowed map[string]struct{}, authority string) {
	allowed[strings.ToLower(authority)] = struct{}{}
	host, port := authority, ""
	if parsedHost, parsedPort, err := net.SplitHostPort(authority); err == nil {
		host, port = parsedHost, parsedPort
	}
	add := func(alias string) {
		if port != "" {
			alias = net.JoinHostPort(alias, port)
		}
		allowed[strings.ToLower(alias)] = struct{}{}
	}
	ip := net.ParseIP(host)
	switch {
	case strings.EqualFold(host, "localhost"):
		add("127.0.0.1")
		add("::1")
	case ip != nil && ip.IsLoopback():
		add("localhost")
	case ip != nil && ip.IsUnspecified():
		add("127.0.0.1")
		add("localhost")
		add("::1")
	}
}

func isBrowserRequest(r *http.Request) bool {
	return hasBrowserEvidence(r) || (!strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/openapi.yaml")
}

func hasBrowserEvidence(r *http.Request) bool {
	// Terminal telemetry uses the browser's operation, so this path alone marks nothing.
	uiPath := strings.HasPrefix(r.URL.Path, "/api/v1/ui/") &&
		(r.Method != http.MethodPost || r.URL.Path != "/api/v1/ui/telemetry")
	if uiPath || r.Header.Get("Origin") != "" || r.Header.Get(WebSessionHeader) != "" ||
		r.Header.Get(WebCSRFHeader) != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return true
	}
	for _, cookie := range r.Cookies() {
		if strings.HasPrefix(cookie.Name, "kata_session_") ||
			strings.HasPrefix(cookie.Name, "__Host-kata_session_") {
			return true
		}
	}
	return false
}

// ordinaryAPIBearerRequest classifies CLI, TUI and federation traffic, leaving
// credential validation to the normal daemon authentication stack. Browser
// evidence always takes precedence over a bearer header.
func ordinaryAPIBearerRequest(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/v1/") &&
		hasBearerHeader(r.Header.Get(authHeader)) &&
		r.Header.Get("Cookie") == "" && !isBrowserRequest(r)
}

// CheckWebStartup applies the daemon's existing remote-access policy to a
// configured browser bind, additionally refuses public literals/hostnames,
// and accepts a tokenless listener only when its trusted-proxy session is
// configured on an explicitly trusted private network.
func CheckWebStartup(listen string, auth config.AuthConfig, insecureReadonly, trustedProxySession bool) error {
	if err := daemonruntime.ValidateNonPublicAddress(listen); err != nil {
		return err
	}
	return checkAuthStartup(listen, authPolicy{
		Token:                                    auth.Token,
		TrustPrivateNetwork:                      auth.TrustPrivateNetwork,
		AllowUnauthenticatedPrivateNetworkWrites: auth.AllowUnauthenticatedPrivateNetworkWrites,
		InsecureReadonly:                         insecureReadonly,
		RequireTokenIdentity:                     auth.RequireTokenIdentity,
		TrustedProxySession:                      trustedProxySession,
	})
}
