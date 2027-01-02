package httpd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
)

const (
	// WebSessionHeader carries the browser session ID.
	WebSessionHeader = "X-Kata-Web-Session"
	// WebCSRFHeader carries the browser session's CSRF token.
	WebCSRFHeader = "X-Kata-CSRF"
	// WebSessionTTL is how long a browser session lasts.
	WebSessionTTL = 24 * time.Hour
)

var (
	// ErrWebSessionInvalid reports a missing or mismatched cookie/session pair.
	ErrWebSessionInvalid = errors.New("web session invalid")
	// ErrWebCSRFInvalid reports a missing or mismatched mutation CSRF value.
	ErrWebCSRFInvalid = errors.New("web CSRF invalid")
	// ErrWebLoginInvalid reports a token that cannot create a browser session.
	ErrWebLoginInvalid = errors.New("web login invalid")
)

// WebSessionManagerConfig configures process-local browser authority.
type WebSessionManagerConfig struct {
	Origin       string
	OriginStable bool
	InstanceID   string
	Clock        func() time.Time
	Entropy      io.Reader
	Writable     bool
	Updates      string
	Auth         config.AuthConfig
	DB           db.Storage
}

// IssuedWebSession contains the cookie and header credentials returned once.
type IssuedWebSession struct {
	Cookie     string
	Session    string
	CSRF       string
	ReturnPath string
	Principal  Principal
	Writable   bool
	Updates    string
}

type webSessionState struct {
	csrfHash  [32]byte
	principal Principal
	expiresAt time.Time
}

// WebSessionManager owns process-local browser sessions.
type WebSessionManager struct {
	mu           sync.Mutex
	origin       string
	originStable bool
	instanceID   string
	cookieName   string
	cookieValue  string
	cookieHash   [32]byte
	secureCookie bool
	clock        func() time.Time
	entropy      io.Reader
	writable     bool
	updates      string
	auth         config.AuthConfig
	db           db.Storage
	sessions     map[[32]byte]webSessionState
}

// NewWebSessionManager constructs isolated browser authority for one origin.
func NewWebSessionManager(cfg WebSessionManagerConfig) (*WebSessionManager, error) {
	origin, err := url.Parse(cfg.Origin)
	if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" {
		return nil, errors.New("web session manager requires an HTTP or HTTPS origin")
	}
	if cfg.InstanceID == "" {
		return nil, errors.New("web session manager requires an instance ID")
	}
	for _, r := range cfg.InstanceID {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return nil, errors.New("web session manager instance ID must be alphanumeric")
		}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	entropy := cfg.Entropy
	if entropy == nil {
		entropy = randReader{}
	}
	updates := cfg.Updates
	if updates == "" {
		updates = "poll"
	}
	cookieName := "kata_session_" + cfg.InstanceID
	secure := origin.Scheme == "https"
	if secure {
		cookieName = "__Host-" + cookieName
	}
	manager := &WebSessionManager{
		origin:       cfg.Origin,
		originStable: cfg.OriginStable,
		instanceID:   cfg.InstanceID,
		cookieName:   cookieName,
		secureCookie: secure,
		clock:        clock,
		entropy:      entropy,
		writable:     cfg.Writable,
		updates:      updates,
		auth:         cfg.Auth,
		db:           cfg.DB,
		sessions:     make(map[[32]byte]webSessionState),
	}
	cookieValue, err := manager.randomValue()
	if err != nil {
		return nil, err
	}
	manager.cookieValue = cookieValue
	manager.cookieHash = sha256.Sum256([]byte(cookieValue))
	return manager, nil
}

// randReader keeps crypto/rand behind io.Reader without exposing it in tests.
type randReader struct{}

func (randReader) Read(p []byte) (int, error) { return rand.Read(p) }

// IssueSession generates independent per-tab session-header and CSRF values.
// The ambient cookie is shared by this manager so one tab cannot overwrite
// another tab's cookie while the header still isolates their authority.
func (m *WebSessionManager) IssueSession(principal Principal, returnPath string) (IssuedWebSession, error) {
	normalized, err := normalizeWebReturnPath(returnPath)
	if err != nil {
		return IssuedWebSession{}, err
	}
	session, err := m.randomValue()
	if err != nil {
		return IssuedWebSession{}, err
	}
	csrf, err := m.randomValue()
	if err != nil {
		return IssuedWebSession{}, err
	}
	sessionKey := sha256.Sum256([]byte(session))
	expiresAt := m.clock().Add(WebSessionTTL)
	if principal.ExpiresAt != nil && principal.ExpiresAt.Before(expiresAt) {
		expiresAt = *principal.ExpiresAt
	}
	m.mu.Lock()
	m.sessions[sessionKey] = webSessionState{
		csrfHash:  sha256.Sum256([]byte(csrf)),
		principal: principal,
		expiresAt: expiresAt,
	}
	m.mu.Unlock()
	return IssuedWebSession{
		Cookie: m.cookieValue, Session: session, CSRF: csrf, ReturnPath: normalized,
		Principal: principal, Writable: m.CanWrite(principal), Updates: m.updates,
	}, nil
}

// Authenticate validates a cookie and session-header pair.
func (m *WebSessionManager) Authenticate(ctx context.Context, cookie, session string) (Principal, error) {
	key := sha256.Sum256([]byte(session))
	m.mu.Lock()
	state, ok := m.sessions[key]
	m.mu.Unlock()
	presented := sha256.Sum256([]byte(cookie))
	if !ok || subtle.ConstantTimeCompare(presented[:], m.cookieHash[:]) != 1 ||
		!m.clock().Before(state.expiresAt) {
		if ok {
			m.Logout(session)
		}
		return Principal{}, ErrWebSessionInvalid
	}
	if state.principal.Kind == PrincipalDBToken && !m.databaseTokenActive(ctx, state.principal) {
		m.Logout(session)
		return Principal{}, ErrWebSessionInvalid
	}
	return state.principal, nil
}

func (m *WebSessionManager) databaseTokenActive(ctx context.Context, principal Principal) bool {
	if m.db == nil || principal.TokenID == 0 {
		return false
	}
	tokens, err := m.db.ListAPITokens(ctx)
	if err != nil {
		return false
	}
	for _, token := range tokens {
		if token.ID == principal.TokenID {
			if token.RevokedAt != nil || (token.ExpiresAt != nil && !m.clock().Before(*token.ExpiresAt)) {
				return false
			}
			return token.Actor == principal.Actor && sameWebTokenScope(token.Scope, principal.Scope) &&
				sameWebTokenExpiry(token.ExpiresAt, principal.ExpiresAt)
		}
	}
	return false
}

func sameWebTokenScope(left, right *db.APITokenScope) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func sameWebTokenExpiry(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

// CheckCSRF validates a CSRF value against an existing session.
func (m *WebSessionManager) CheckCSRF(session, csrf string) error {
	key := sha256.Sum256([]byte(session))
	m.mu.Lock()
	state, ok := m.sessions[key]
	m.mu.Unlock()
	presented := sha256.Sum256([]byte(csrf))
	if !ok || subtle.ConstantTimeCompare(presented[:], state.csrfHash[:]) != 1 {
		return ErrWebCSRFInvalid
	}
	return nil
}

// Logout invalidates the session identified by its header value.
func (m *WebSessionManager) Logout(session string) {
	m.mu.Lock()
	delete(m.sessions, sha256.Sum256([]byte(session)))
	m.mu.Unlock()
}

// Login validates an existing daemon token and creates a browser session.
func (m *WebSessionManager) Login(ctx context.Context, token, returnPath string) (IssuedWebSession, error) {
	principal, err := m.authenticateLogin(ctx, token)
	if err != nil {
		return IssuedWebSession{}, err
	}
	return m.IssueSession(principal, returnPath)
}

func (m *WebSessionManager) authenticateLogin(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, ErrWebLoginInvalid
	}
	if m.auth.Token != "" && constantTimeStringEqual(token, m.auth.Token) {
		kind := PrincipalStaticToken
		if m.auth.RequireTokenIdentity {
			kind = PrincipalBootstrap
		}
		return Principal{Kind: kind}, nil
	}
	if !m.auth.RequireTokenIdentity || m.db == nil {
		return Principal{}, ErrWebLoginInvalid
	}
	tokenRow, err := m.db.ResolveAPIToken(ctx, token)
	if err != nil {
		return Principal{}, ErrWebLoginInvalid
	}
	return PrincipalFromAPIToken(tokenRow), nil
}

func constantTimeStringEqual(a, b string) bool {
	aHash := sha256.Sum256([]byte(a))
	bHash := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(aHash[:], bHash[:]) == 1
}

func (m *WebSessionManager) randomValue() (string, error) {
	raw := make([]byte, 32)
	if _, err := io.ReadFull(m.entropy, raw); err != nil {
		return "", fmt.Errorf("generate web credential: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func normalizeWebReturnPath(value string) (string, error) {
	if value == "" {
		return "/kata", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return "", errors.New("web return path must be a same-origin absolute path")
	}
	return parsed.RequestURI(), nil
}

// CookieName returns the instance-scoped browser cookie name.
func (m *WebSessionManager) CookieName() string { return m.cookieName }

// Cookie builds the browser cookie with origin-appropriate attributes.
func (m *WebSessionManager) Cookie(value string) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // Secure must remain false for browser-supported HTTP loopback origins.
		Name: m.cookieName, Value: value, Path: "/", HttpOnly: true,
		Secure: m.secureCookie, SameSite: http.SameSiteStrictMode,
	}
}

// Writable reports whether this manager may authorize browser mutations.
func (m *WebSessionManager) Writable() bool { return m.writable }

// CanWrite reports whether listener policy and the authenticated browser
// principal both permit ordinary mutations.
func (m *WebSessionManager) CanWrite(principal Principal) bool {
	return m.writable && PrincipalAllowsWebWrites(principal)
}

// CanAdministerAccess reports narrow source-daemon team and project-policy authority.
// It never grants ordinary attributed writes or target-daemon administration.
func (m *WebSessionManager) CanAdministerAccess(principal Principal) bool {
	return m.writable && (principal.Kind == PrincipalBootstrap || principal.Kind == PrincipalStaticToken)
}

func browserAccessAdministrationRequest(r *http.Request) bool {
	parts, ok := escapedPathSegments(r.URL)
	if !ok || len(parts) < 3 || parts[0] != "api" || parts[1] != "v1" {
		return false
	}
	if len(parts) == 4 && parts[2] == "embeddings" && parts[3] == "local" {
		return r.Method == http.MethodPost
	}
	if parts[2] == "teams" {
		return (len(parts) == 3 && r.Method == http.MethodPost) ||
			(len(parts) == 4 && r.Method == http.MethodDelete) ||
			(len(parts) == 6 && parts[4] == "members" && (r.Method == http.MethodPut || r.Method == http.MethodDelete))
	}
	if parts[2] == "tokens" {
		return r.Method == http.MethodPost && (len(parts) == 3 || (len(parts) == 6 && parts[4] == "actions" && parts[5] == "revoke"))
	}
	return r.Method == http.MethodPut && parts[2] == "projects" &&
		((len(parts) == 5 && parts[4] == "access") || (len(parts) == 6 && parts[4] == "cron" && parts[5] == "access"))
}

// escapedPathSegments splits the escaped path before unescaping each segment,
// as the HTTP router does, so an encoded slash stays inside its segment.
func escapedPathSegments(u *url.URL) ([]string, bool) {
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	for i, part := range parts {
		segment, err := url.PathUnescape(part)
		if err != nil {
			return nil, false
		}
		parts[i] = segment
	}
	return parts, true
}

// PrincipalAllowsWebWrites reports whether principal may write through the web
// UI.
func PrincipalAllowsWebWrites(principal Principal) bool {
	if principal.ReadOnly() {
		return false
	}
	switch principal.Kind {
	case PrincipalBootstrap, PrincipalTrustedProxyAbsent:
		return false
	default:
		return true
	}
}

// Updates reports whether the browser should subscribe with SSE or poll.
func (m *WebSessionManager) Updates() string { return m.updates }

// Origin returns the canonical browser origin for this daemon.
func (m *WebSessionManager) Origin() string { return m.origin }

// OriginStable reports whether browser origin-local state survives restarts.
func (m *WebSessionManager) OriginStable() bool { return m.originStable }

type webListenerContextKey struct{}
type webSessionContextKey struct{}
type webSessionRevalidationContextKey struct{}

// WithWebSession marks ctx as an authenticated browser session for principal.
func WithWebSession(ctx context.Context, principal Principal) context.Context {
	ctx = context.WithValue(ctx, webSessionContextKey{}, true)
	if principal.Kind != "" {
		ctx = WithPrincipal(ctx, principal)
	}
	return ctx
}

// WebSessionAuthenticated reports whether a browser session authenticated the
// request.
func WebSessionAuthenticated(ctx context.Context) bool {
	value, _ := ctx.Value(webSessionContextKey{}).(bool)
	return value
}

// WithWebSessionRevalidation lets a long request recheck its browser session
// later.
func WithWebSessionRevalidation(
	ctx context.Context,
	manager *WebSessionManager,
	cookie string,
	session string,
) context.Context {
	return context.WithValue(ctx, webSessionRevalidationContextKey{}, func(checkCtx context.Context) error {
		_, err := manager.Authenticate(checkCtx, cookie, session)
		return err
	})
}

func revalidateBrowserSession(ctx context.Context) error {
	revalidate, _ := ctx.Value(webSessionRevalidationContextKey{}).(func(context.Context) error)
	if revalidate == nil {
		return nil
	}
	return revalidate(ctx)
}

func revalidateSSEAuthority(ctx context.Context) error {
	if err := revalidateHostAccess(ctx); err != nil {
		return err
	}
	return revalidateBrowserSession(ctx)
}

// RequireBrowserSession authenticates browser requests by their session cookie
// and headers.
func RequireBrowserSession(manager *WebSessionManager, policy ListenerPolicy, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), webListenerContextKey{}, policy))
		if !browserSessionRequired(r, policy, manager) {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie(manager.CookieName())
		if err != nil {
			writeWebSessionError(w, http.StatusUnauthorized, "web_session_required", policy)
			return
		}
		sessionValue := r.Header.Get(WebSessionHeader)
		principal, err := manager.Authenticate(r.Context(), cookie.Value, sessionValue)
		if err != nil || (principal.Kind == PrincipalWebLocal && policy.Kind == ListenerSharedTCP && !policy.AllowLocalSession) {
			writeWebSessionError(w, http.StatusUnauthorized, "web_session_required", policy)
			return
		}
		if principal.Scope != nil && !issueScopedRouteAllowed(r.Method, r.URL.Path) {
			writeWebSessionError(w, http.StatusForbidden, "scoped_operation_forbidden", policy)
			return
		}
		if principal.Kind == PrincipalWebLocal && !webLocalSPARequestAllowed(r) {
			writeWebSessionError(w, http.StatusForbidden, "web_local_operation_forbidden", policy)
			return
		}
		if IsMutation(r.Method) {
			isLogout := r.Method == http.MethodDelete && r.URL.Path == "/api/v1/ui/session"
			canWrite := manager.CanWrite(principal) || (manager.CanAdministerAccess(principal) && browserAccessAdministrationRequest(r))
			if !isLogout && !canWrite {
				writeWebSessionError(w, http.StatusForbidden, "read_only", policy)
				return
			}
			if err := manager.CheckCSRF(sessionValue, r.Header.Get(WebCSRFHeader)); err != nil {
				writeWebSessionError(w, http.StatusForbidden, "csrf_invalid", policy)
				return
			}
		}
		ctx := WithWebSession(r.Context(), principal)
		ctx = WithWebSessionRevalidation(ctx, manager, cookie.Value, sessionValue)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Add("Vary", "Cookie")
		w.Header().Add("Vary", WebSessionHeader)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// PromoClaimPath is the browser-only route that claims the Kenn app notice.
const PromoClaimPath = "/api/v1/ui/promo"

func webLocalSPARequestAllowed(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/daemon/settings":
		return r.Method == http.MethodGet || r.Method == http.MethodPut
	case "/api/v1/embeddings/local":
		return r.Method == http.MethodGet || r.Method == http.MethodPost || r.Method == http.MethodDelete
	case "/api/v1/ui/snapshot", "/api/v1/ui/references", "/api/v1/ui/issue-reference", "/api/v1/ui/daemons", "/api/v1/ui/folders", PathEventsStreamPath:
		return r.Method == http.MethodGet
	case "/api/v1/ui/session":
		return r.Method == http.MethodDelete
	case "/api/v1/cron/jobs", "/api/v1/cron/runs":
		// The Cron page reads the fleet history; every cron write stays closed.
		return r.Method == http.MethodGet
	case "/api/v1/projects", "/api/v1/ui/telemetry", "/api/v1/ui/github-import", PromoClaimPath:
		return r.Method == http.MethodPost
	}
	if strings.HasPrefix(r.URL.Path, WebDaemonProxyPrefix+"/") {
		innerPath := strings.TrimPrefix(r.URL.Path, WebDaemonProxyPrefix)
		return WebDaemonProxyRequestAllowed(r, innerPath)
	}

	const projectPrefix = "/api/v1/projects/"
	if !strings.HasPrefix(r.URL.Path, projectPrefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, projectPrefix), "/")
	if len(parts) < 2 {
		return false
	}
	if _, err := strconv.ParseInt(parts[0], 10, 64); err != nil {
		return false
	}

	switch parts[1] {
	case "federation":
		return len(parts) == 3 && parts[2] == "status" && r.Method == http.MethodGet
	case "issue-sync":
		return len(parts) == 4 && parts[2] == "github" && parts[3] == "status" && r.Method == http.MethodGet
	case "metadata", "imports":
		return len(parts) == 2 && r.Method == http.MethodPost
	case "recurrences":
		return (len(parts) == 2 && (r.Method == http.MethodGet || r.Method == http.MethodPost)) ||
			(len(parts) == 3 && (r.Method == http.MethodPatch || r.Method == http.MethodDelete))
	case "issues":
		return webLocalIssueRequestAllowed(r, parts[2:])
	default:
		return false
	}
}

func webLocalIssueRequestAllowed(r *http.Request, parts []string) bool {
	if len(parts) == 4 && parts[1] == "attachments" && parts[3] == "content" {
		return r.Method == http.MethodGet
	}
	if len(parts) == 0 {
		return r.Method == http.MethodPost
	}
	if len(parts) == 1 {
		return r.Method == http.MethodPatch
	}
	if len(parts) == 2 {
		switch parts[1] {
		case "labels":
			// PATCH swaps labels in one request: the same authority as
			// adding or removing one label.
			return r.Method == http.MethodPost || r.Method == http.MethodPatch
		case "comments", "links", "metadata", "notifications", "attachments":
			return r.Method == http.MethodPost
		case "actions":
			return false
		}
	}
	if len(parts) == 3 {
		if parts[1] == "attachments" && parts[2] == "links" {
			return r.Method == http.MethodPost
		}
		if parts[1] == "labels" {
			return r.Method == http.MethodDelete
		}
		if parts[1] == "actions" && r.Method == http.MethodPost {
			switch parts[2] {
			case "assign", "claim", "close", "move", "priority", "reopen", "unassign":
				return true
			}
		}
	}
	return false
}

func browserSessionRequired(r *http.Request, policy ListenerPolicy, manager *WebSessionManager) bool {
	if !policy.RequireBrowserSession || !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		return false
	}
	if r.URL.Path == pathPing || r.URL.Path == pathHealth || isWebSessionBootstrapRequest(r) {
		return false
	}
	if r.URL.Path == PathDoctor &&
		(policy.Kind == ListenerBrowser || isBrowserRequest(r)) &&
		!ordinaryAPIBearerRequest(r) {
		return true
	}
	if !manager.Writable() && r.Method == http.MethodGet && r.URL.Path != PathEventsStreamPath {
		return r.Header.Get(WebSessionHeader) != ""
	}
	// Login-mode listeners also serve ordinary bearer clients. Only configured
	// bearer authentication can take this path; a keyless browser listener must
	// never upgrade an arbitrary Authorization header to owner authority.
	if (manager.auth.Token != "" || manager.auth.RequireTokenIdentity) && ordinaryAPIBearerRequest(r) {
		return false
	}
	if policy.Kind == ListenerSharedTCP {
		if manager.auth.Token != "" && r.Header.Get(authHeader) != "" &&
			r.Header.Get("Origin") == "" && r.Header.Get(WebSessionHeader) == "" &&
			r.Header.Get("Cookie") == "" &&
			r.Header.Get(WebCSRFHeader) == "" && r.Header.Get("Sec-Fetch-Site") == "" {
			return false
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/ui/") {
			_, cookieErr := r.Cookie(manager.CookieName())
			unmarked := r.Header.Get("Origin") == "" && r.Header.Get(WebSessionHeader) == "" &&
				r.Header.Get("Sec-Fetch-Site") == "" &&
				errors.Is(cookieErr, http.ErrNoCookie)
			if manager.auth.Token == "" && unmarked && directBackendRequest(r, policy,
				manager.auth.AllowUnauthenticatedPrivateNetworkWrites) {
				return false
			}
			return true
		}
		if r.Header.Get("Origin") != "" || r.Header.Get(WebSessionHeader) != "" ||
			r.Header.Get(WebCSRFHeader) != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			return true
		}
		if _, err := r.Cookie(manager.CookieName()); err == nil {
			return true
		}
		if manager.auth.Token != "" && r.Header.Get(authHeader) != "" {
			return false
		}
		return !directBackendRequest(r, policy,
			manager.auth.AllowUnauthenticatedPrivateNetworkWrites)
	}
	return true
}

func isWebSessionBootstrapRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/ui/session/login", "/api/v1/ui/session/local", "/api/v1/ui/session/proxy":
		return true
	default:
		return false
	}
}

func directBackendRequest(r *http.Request, policy ListenerPolicy, allowPrivateNetwork bool) bool {
	backendAuthorities := make(map[string]struct{})
	if authority, err := config.NormalizeWebHostAuthority(policy.BackendAuthority); err == nil {
		addAllowedAuthority(backendAuthorities, authority)
	}
	for _, configured := range policy.AllowedHosts {
		if authority, err := config.NormalizeWebHostAuthority(configured); err == nil {
			addAllowedAuthority(backendAuthorities, authority)
		}
	}
	if _, ok := backendAuthorities[strings.ToLower(r.Host)]; !ok || r.Host == "" {
		return false
	}
	if allowPrivateNetwork {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeWebSessionError(w http.ResponseWriter, status int, code string, policy ListenerPolicy) {
	if policy.Origin != "" {
		w.Header().Set(daemonruntime.WebOriginHeader, policy.Origin)
	}
	authentication := policy.WebAuthentication
	if authentication == "" && policy.AllowLocalSession {
		authentication = "loopback"
	}
	if authentication != "" {
		w.Header().Set(daemonruntime.WebAuthenticationHeader, authentication)
	}
	api.WriteEnvelope(w, status, code, "browser session authorization failed")
}
