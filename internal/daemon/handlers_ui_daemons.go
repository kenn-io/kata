package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/textsafe"
)

const (
	webDaemonHeaderName   = "X-Kata-Web-Daemon"
	webDaemonProxyPrefix  = "/api/v1/ui/proxy"
	webDaemonHealthTTL    = 5 * time.Second
	webDaemonProxyTimeout = 30 * time.Second
)

// webDaemonProbeTimeout is a var so tests can exercise the timeout without waiting it out.
var webDaemonProbeTimeout = 2 * time.Second

var (
	errWebDaemonRedirectForbidden = errors.New("daemon redirect forbidden")
	errWebDaemonUpgradeRequired   = errors.New("daemon UI contract upgrade required")
)

type webDaemonResponse struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Default bool   `json:"default"`
	Local   bool   `json:"local"`
	Auth    string `json:"auth"`
	Health  string `json:"health"`
	Hint    string `json:"hint,omitempty"`
}

type webDaemonRosterResponse struct {
	Daemons                  []webDaemonResponse `json:"daemons"`
	RepositoryLinkingAllowed bool                `json:"repository_linking_allowed"`
}

type resolvedWebDaemon struct {
	id, baseURL, token   string
	local                bool
	credentialConfigured bool
	allowInsecure        bool
}

type webDaemonHealthEntry struct {
	state   string
	expires time.Time
}

type webDaemonInflightProbe struct {
	done  chan struct{}
	state string
}

type webDaemonGateway struct {
	catalog             []config.CatalogDaemonConfig
	syncHubs            map[string]bool
	active              string
	localMux            *http.ServeMux
	sessions            *WebSessionManager
	insecureReadonly    bool
	trustPrivateNetwork bool

	mu            sync.Mutex
	fallbackShown bool
	health        map[string]webDaemonHealthEntry
	inflight      map[string]*webDaemonInflightProbe
	proxies       map[string]http.Handler
}

func registerWebDaemonHandlers(mux *http.ServeMux, cfg ServerConfig) {
	gateway := &webDaemonGateway{
		catalog:  append([]config.CatalogDaemonConfig(nil), cfg.WebDaemons...),
		syncHubs: make(map[string]bool, len(cfg.WebSyncHubs)),
		active:   strings.TrimSpace(cfg.ActiveWebDaemon), localMux: mux,
		sessions: cfg.WebSessions, insecureReadonly: cfg.InsecureReadonly,
		trustPrivateNetwork: cfg.Auth.TrustPrivateNetwork,
		health:              make(map[string]webDaemonHealthEntry),
		inflight:            make(map[string]*webDaemonInflightProbe),
		proxies:             make(map[string]http.Handler),
	}
	for _, name := range cfg.WebSyncHubs {
		gateway.syncHubs[name] = true
	}
	mux.HandleFunc(http.MethodGet+" /api/v1/ui/daemons", gateway.list)
	mux.Handle(webDaemonProxyPrefix+"/", http.StripPrefix(webDaemonProxyPrefix, gateway))
}

func (g *webDaemonGateway) includeLocalFallback(catalog, visible []config.CatalogDaemonConfig) bool {
	for _, daemon := range catalog {
		if daemon.Local {
			return false
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fallbackShown = g.fallbackShown || len(visible) == 0
	return g.fallbackShown
}

func (g *webDaemonGateway) list(w http.ResponseWriter, r *http.Request) {
	catalog, err := g.visibleCatalog(r.Context())
	if err != nil {
		slog.Error("web daemon roster project authority", "err", err)
		writeWebDaemonError(w, http.StatusInternalServerError, "internal")
		return
	}
	selected := r.Header.Get(webDaemonHeaderName)
	resolved := make([]resolvedWebDaemon, len(catalog))
	states := make([]string, len(catalog))
	var wg sync.WaitGroup
	wg.Add(len(catalog))
	for i := range catalog {
		go func() {
			defer wg.Done()
			target, err := resolveWebDaemon(catalog[i])
			resolved[i] = target
			if err != nil {
				states[i] = "auth_required"
				return
			}
			states[i] = g.daemonHealth(r.Context(), resolved[i], g.syncHubs[catalog[i].Name])
		}()
	}
	wg.Wait()

	visible := make([]config.CatalogDaemonConfig, 0, len(catalog))
	var visibleIndexes []int
	for i, configured := range catalog {
		if !g.syncHubs[configured.Name] || configured.Name == g.active || configured.Name == selected || states[i] == "connected" {
			visible = append(visible, configured)
			visibleIndexes = append(visibleIndexes, i)
		}
	}
	defaultID := g.defaultID(visible)
	if g.includeLocalFallback(catalog, visible) {
		fallback := g.localFallbackDaemon()
		visible = append(visible, fallback)
		catalog = append(catalog, fallback)
		resolved = append(resolved, resolvedWebDaemon{id: fallback.Name, local: true})
		states = append(states, "connected")
		visibleIndexes = append(visibleIndexes, len(catalog)-1)
	}
	if defaultID == "" {
		defaultID = g.defaultID(visible)
	}
	out := webDaemonRosterResponse{
		Daemons:                  make([]webDaemonResponse, 0, len(catalog)),
		RepositoryLinkingAllowed: checkWebLocalActiveDaemon() == nil,
	}
	for _, i := range visibleIndexes {
		configured := catalog[i]
		d := resolved[i]
		auth := "none"
		if d.credentialConfigured {
			auth = "token"
		}
		hint := ""
		switch states[i] {
		case "down":
			hint = "daemon is not reachable"
		case "upgrade_required":
			hint = "daemon does not support the Kata web UI"
		}
		out.Daemons = append(out.Daemons, webDaemonResponse{
			ID: configured.Name, URL: redactWebDaemonURL(d.baseURL),
			Default: configured.Name == defaultID, Local: d.local, Auth: auth,
			Health: states[i], Hint: hint,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	if err := json.MarshalWrite(w, out); err != nil {
		slog.Debug("write web daemon roster", "err", err)
	}
}

func (g *webDaemonGateway) visibleCatalog(ctx context.Context) ([]config.CatalogDaemonConfig, error) {
	catalog := g.effectiveCatalog()
	hidesProjects, err := projectPolicyHidesProjects(ctx)
	if err != nil {
		return nil, err
	}
	if hidesProjects {
		// No project delegation protocol exists for configured target tokens.
		// Do not expose or probe another daemon's authority on behalf of a
		// user whom project policy limits.
		visible := make([]config.CatalogDaemonConfig, 0, len(catalog))
		for _, configured := range catalog {
			if configured.Local {
				visible = append(visible, configured)
			}
		}
		catalog = visible
	}
	if insecureReadonlyRequest(ctx) {
		visible := make([]config.CatalogDaemonConfig, 0, len(catalog))
		for _, configured := range catalog {
			if !webDaemonCredentialsConfigured(configured) {
				visible = append(visible, configured)
			}
		}
		catalog = visible
	}
	if len(catalog) == 0 && (hidesProjects || insecureReadonlyRequest(ctx)) {
		// Preserve the source daemon's ordinary local authority when a
		// limited or anonymous-read-only principal cannot use any catalog
		// target. Use the same synthetic ID in selection below.
		return []config.CatalogDaemonConfig{g.localFallbackDaemon()}, nil
	}
	return catalog, nil
}

func (g *webDaemonGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", webDaemonHeaderName)
	if !webDaemonProxyRequestAllowed(r, r.URL.Path) {
		writeWebDaemonError(w, http.StatusForbidden, "web_daemon_operation_forbidden")
		return
	}
	policy := g.sourcePolicy(r.Context())
	readOnlyProjectRequest, rejected := classifyWebDaemonProjectRequest(w, r)
	if rejected {
		return
	}
	if rejectWebDaemonTUIClose(w, r) {
		return
	}
	if isMutation(r.Method) && !readOnlyProjectRequest && !policy.writable {
		writeWebDaemonError(w, http.StatusForbidden, "read_only")
		return
	}
	requestedDaemon := strings.TrimSpace(r.Header.Get(webDaemonHeaderName))
	d, err := g.selectDaemon(r.Context(), requestedDaemon)
	if err != nil {
		if errors.Is(err, errWebDaemonSourceAuthority) {
			slog.Error("web daemon proxy project authority", "err", err)
			writeWebDaemonError(w, http.StatusInternalServerError, "internal")
			return
		}
		if requestedDaemon != "" {
			hidesProjects, err := projectPolicyHidesProjects(r.Context())
			if err != nil {
				slog.Error("web daemon proxy project authority", "err", err)
				writeWebDaemonError(w, http.StatusInternalServerError, "internal")
				return
			}
			if hidesProjects {
				// Keep configured targets hidden while giving a limited principal
				// the same denial as a target that resolved but has no delegated grant.
				writeWebDaemonError(w, http.StatusForbidden, "project_authority_not_delegated")
				return
			}
			if policy.insecureReadonly {
				writeWebDaemonError(w, http.StatusForbidden, "web_daemon_readonly_target_forbidden")
				return
			}
		}
		writeWebDaemonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !d.local {
		hidesProjects, err := projectPolicyHidesProjects(r.Context())
		if err != nil {
			slog.Error("web daemon proxy project authority", "err", err)
			writeWebDaemonError(w, http.StatusInternalServerError, "internal")
			return
		}
		if hidesProjects {
			// Configured target credentials carry no delegated project grant.
			// A source that project policy limits cannot borrow their wider authority.
			writeWebDaemonError(w, http.StatusForbidden, "project_authority_not_delegated")
			return
		}
		policy = delegatedWebDaemonSourcePolicy(policy)
		if isMutation(r.Method) && !readOnlyProjectRequest && !policy.writable {
			writeWebDaemonError(w, http.StatusForbidden, "read_only")
			return
		}
		if isMutation(r.Method) && !readOnlyProjectRequest {
			allowed, err := g.targetAllowsWebDaemonMutation(r.Context(), d, policy)
			if err != nil {
				writeWebDaemonError(w, http.StatusBadGateway, "daemon_authority_unavailable")
				return
			}
			if !allowed {
				writeWebDaemonError(w, http.StatusForbidden, "read_only")
				return
			}
		}
	}
	if r.URL.Path == pathEventsStreamPath && (!d.local || policy.insecureReadonly) {
		writeWebDaemonError(w, http.StatusForbidden, "web_daemon_stream_forbidden")
		return
	}
	if !d.local && policy.insecureReadonly && d.credentialConfigured {
		writeWebDaemonError(w, http.StatusForbidden, "web_daemon_readonly_target_forbidden")
		return
	}
	stripWebDaemonBrowserCredentials(r.Header)
	if d.local {
		withSnapshotEncoding(g.localMux).ServeHTTP(w, r)
		return
	}
	if timing := snapshotTimingFrom(r.Context()); timing != nil {
		timing.hop = "proxy"
	}
	proxy, err := g.proxy(d)
	if err != nil {
		writeWebDaemonError(w, http.StatusBadRequest, "invalid_daemon_target")
		return
	}
	if upstreamETag, ok := decodeWebDaemonETag(r.Header.Get("If-None-Match"), policy); ok {
		r.Header.Set("If-None-Match", upstreamETag)
	}
	if webDaemonCapabilityPath(r.URL.Path) {
		r.Header.Del("Accept-Encoding")
	}
	proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), webDaemonSourcePolicyKey{}, policy)))
}

func rejectWebDaemonTUIClose(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/actions/close") || r.Body == nil {
		return false
	}
	const maxCloseRequest = 1 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCloseRequest+1))
	if err != nil {
		writeWebDaemonError(w, http.StatusBadRequest, "invalid_close_request")
		return true
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	if len(body) > maxCloseRequest {
		writeWebDaemonError(w, http.StatusRequestEntityTooLarge, "close_request_too_large")
		return true
	}
	var input struct {
		Source string `json:"source"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &input, json.MatchCaseInsensitiveNames(true)) == nil && input.Source == "tui" &&
		(input.Reason == "" || input.Reason == "done") {
		writeWebDaemonError(w, http.StatusForbidden, "web_daemon_operation_forbidden")
		return true
	}
	return false
}

func classifyWebDaemonProjectRequest(w http.ResponseWriter, r *http.Request) (readOnly, rejected bool) {
	if r.Method != http.MethodPost || r.Body == nil ||
		(r.URL.Path != "/api/v1/projects" && r.URL.Path != "/api/v1/projects/resolve") {
		return false, false
	}
	const maxProjectRequest = 1 << 20
	body, err := io.ReadAll(io.LimitReader(r.Body, maxProjectRequest+1))
	if err != nil {
		writeWebDaemonError(w, http.StatusBadRequest, "invalid_project_request")
		return false, true
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	if len(body) > maxProjectRequest {
		writeWebDaemonError(w, http.StatusRequestEntityTooLarge, "project_request_too_large")
		return false, true
	}
	if r.URL.Path == "/api/v1/projects/resolve" {
		var input api.ResolveProjectRequest
		if json.Unmarshal(body, &input.Body, json.MatchCaseInsensitiveNames(true)) != nil {
			return false, false
		}
		if strings.TrimSpace(input.Body.Name) != "" && input.Body.Alias == nil &&
			strings.TrimSpace(input.Body.StartPath) == "" {
			return true, false
		}
		writeWebDaemonError(w, http.StatusForbidden, "web_local_operation_forbidden")
		return false, true
	}
	var input api.InitProjectRequest
	if json.Unmarshal(body, &input.Body, json.MatchCaseInsensitiveNames(true)) != nil {
		return false, false
	}
	if webProjectInitFieldsAllowed(&input) {
		return false, false
	}
	writeWebDaemonError(w, http.StatusForbidden, "web_local_operation_forbidden")
	return false, true
}

type webDaemonSourcePolicyKey struct{}

type webDaemonSourcePolicy struct {
	writable         bool
	insecureReadonly bool
	actorPolicy      string
}

func (g *webDaemonGateway) sourcePolicy(ctx context.Context) webDaemonSourcePolicy {
	principal, _ := PrincipalFromContext(ctx)
	policy := webDaemonSourcePolicy{
		writable:    !g.insecureReadonly && principalAllowsWebWrites(principal),
		actorPolicy: "request",
	}
	if strings.TrimSpace(principal.Actor) != "" {
		policy.actorPolicy = "identity"
	}
	if g.sessions != nil {
		policy.writable = policy.writable && g.sessions.CanWrite(principal)
	}
	policy.insecureReadonly = insecureReadonlyRequest(ctx)
	if policy.insecureReadonly {
		policy.writable = false
	}
	return policy
}

func delegatedWebDaemonSourcePolicy(policy webDaemonSourcePolicy) webDaemonSourcePolicy {
	if policy.actorPolicy == "identity" {
		policy.writable = false
	}
	return policy
}

func (g *webDaemonGateway) targetAllowsWebDaemonMutation(
	ctx context.Context, daemon resolvedWebDaemon, source webDaemonSourcePolicy,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, httpurl.TimeoutFor(daemon.baseURL, webDaemonProbeTimeout))
	defer cancel()
	transport, err := webDaemonBearerTransport(daemon, g.trustPrivateNetwork)
	if err != nil {
		return false, err
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errWebDaemonRedirectForbidden
	}}
	apiClient, err := generated.NewDefaultClient(daemon.baseURL, runtime.WithHTTPClient(boundedProbeDoer{client: client, limit: 64 << 10}))
	if err != nil {
		return false, err
	}
	result, callErr := apiClient.InstanceWithResponse(ctx, func(_ context.Context, request *http.Request) error {
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Cache-Control", "no-cache")
		return nil
	})
	if result == nil {
		return false, callErr
	}
	response := result.HTTPResponse
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return false, fmt.Errorf("target capability response status %d", response.StatusCode)
	}
	var instance struct {
		ContractVersion string             `json:"web_ui_contract_version"`
		Capabilities    api.UICapabilities `json:"web_ui_capabilities"`
	}
	if err := json.Unmarshal(result.Body, &instance); err != nil {
		return false, err
	}
	if instance.ContractVersion != api.UISnapshotContractVersion {
		return false, errWebDaemonUpgradeRequired
	}
	_, compatible := webDaemonEffectiveActorPolicy(instance.Capabilities.ActorPolicy, source.actorPolicy)
	return instance.Capabilities.Writable && compatible, nil
}

// webDaemonEffectiveActorPolicy reports the actor policy a proxied write runs
// under and whether the source may write through the target at all. A
// request-actor source may write through a target credential bound to an
// account: the target records each write as that account, as it does for the
// CLI using the same catalog token, so the browser cannot claim another actor.
// An identity-bound source stays read-only through any target because Kata has
// no delegated-identity protocol to carry its account across the hop.
func webDaemonEffectiveActorPolicy(target, source string) (string, bool) {
	switch {
	case target == source:
		return source, true
	case source == "request" && target == "identity":
		return target, true
	default:
		return source, false
	}
}

func (g *webDaemonGateway) effectiveCatalog() []config.CatalogDaemonConfig {
	hasLocal := false
	visible := make([]config.CatalogDaemonConfig, 0, len(g.catalog))
	for _, entry := range g.catalog {
		// Profiles belong to another process, and configured Unix APIs have
		// no browser gateway. Neither can be a browser switcher target.
		if entry.Home == "" && !strings.HasPrefix(strings.TrimSpace(entry.URL), "unix://") {
			hasLocal = hasLocal || entry.Local
			visible = append(visible, entry)
		}
	}
	if len(visible) == 0 || (g.active == "" && !hasLocal) {
		visible = append(visible, g.localFallbackDaemon())
	}
	return visible
}

func (g *webDaemonGateway) localFallbackDaemon() config.CatalogDaemonConfig {
	name := "local"
	for {
		collision := false
		for _, entry := range g.catalog {
			if entry.Name == name {
				collision = true
				break
			}
		}
		if !collision {
			break
		}
		name += "-local"
	}
	return config.CatalogDaemonConfig{Name: name, Local: true}
}

func (g *webDaemonGateway) defaultID(catalog []config.CatalogDaemonConfig) string {
	if g.active != "" {
		for _, d := range catalog {
			if d.Name == g.active {
				return g.active
			}
		}
	}
	for _, d := range catalog {
		if d.Local {
			return d.Name
		}
	}
	if len(catalog) > 0 {
		return catalog[0].Name
	}
	return ""
}

// errWebDaemonSourceAuthority reports that the source daemon could not read
// the principal's project authority, which is an internal failure rather than
// a bad target selection.
var errWebDaemonSourceAuthority = errors.New("web daemon source authority unavailable")

func (g *webDaemonGateway) selectDaemon(ctx context.Context, requested string) (resolvedWebDaemon, error) {
	catalog, err := g.visibleCatalog(ctx)
	if err != nil {
		return resolvedWebDaemon{}, fmt.Errorf("%w: %w", errWebDaemonSourceAuthority, err)
	}
	id := strings.TrimSpace(requested)
	if id == "" {
		id = g.defaultID(catalog)
	}
	for _, d := range catalog {
		if d.Name == id {
			resolved, err := resolveWebDaemon(d)
			if err != nil {
				return resolvedWebDaemon{}, errors.New("daemon_auth_required")
			}
			if !resolved.local && resolved.baseURL == "" {
				return resolvedWebDaemon{}, errors.New("invalid_daemon_target")
			}
			return resolved, nil
		}
	}
	if id == g.localFallbackDaemon().Name && len(g.syncHubs) > 0 {
		return resolveWebDaemon(g.localFallbackDaemon())
	}
	return resolvedWebDaemon{}, errors.New("unknown_daemon")
}

func resolveWebDaemon(d config.CatalogDaemonConfig) (resolvedWebDaemon, error) {
	resolved := resolvedWebDaemon{
		id: d.Name, local: d.Local, credentialConfigured: webDaemonCredentialsConfigured(d),
		allowInsecure: d.AllowInsecure,
	}
	if d.Local {
		return resolved, nil
	}
	trimmed := strings.TrimSpace(d.URL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Opaque != "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(trimmed, "#") {
		return resolved, nil
	}
	canonical, err := httpurl.CanonicalHTTPOrigin(trimmed)
	if err != nil {
		return resolved, nil
	}
	parsed, err = url.Parse(canonical)
	if err != nil {
		return resolved, nil
	}
	if parsed.Scheme == "http" && !d.AllowInsecure {
		if err := daemonruntime.ValidateNonPublicAddress(net.JoinHostPort(parsed.Hostname(), "1")); err != nil {
			return resolved, nil
		}
	}
	resolved.baseURL = canonical
	resolved.token, err = d.ClientToken()
	return resolved, err
}

func webDaemonCredentialsConfigured(d config.CatalogDaemonConfig) bool {
	return d.HasClientToken()
}

func redactWebDaemonURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func webDaemonLogValue(value string) string {
	return textsafe.Line(value)
}

func (g *webDaemonGateway) daemonHealth(ctx context.Context, d resolvedWebDaemon, fresh bool) string {
	if d.local {
		return "connected"
	}
	if d.baseURL == "" {
		return "down"
	}
	key := strings.Join([]string{d.id, d.baseURL, d.token}, "\x00")
	g.mu.Lock()
	if cached, ok := g.health[key]; !fresh && ok && time.Now().Before(cached.expires) {
		g.mu.Unlock()
		return cached.state
	}
	if probe, ok := g.inflight[key]; ok {
		g.mu.Unlock()
		select {
		case <-probe.done:
			if probe.state == "" && ctx.Err() == nil {
				return g.daemonHealth(ctx, d, fresh)
			}
			if probe.state == "" {
				return "down"
			}
			return probe.state
		case <-ctx.Done():
			return "down"
		}
	}
	probe := &webDaemonInflightProbe{done: make(chan struct{})}
	g.inflight[key] = probe
	g.mu.Unlock()

	state := probeWebDaemon(ctx, d, g.trustPrivateNetwork)
	g.mu.Lock()
	if ctx.Err() == nil {
		probe.state = state
		g.health[key] = webDaemonHealthEntry{state: state, expires: time.Now().Add(webDaemonHealthTTL)}
	}
	delete(g.inflight, key)
	close(probe.done)
	g.mu.Unlock()
	return state
}

func probeWebDaemon(parent context.Context, d resolvedWebDaemon, trustPrivateNetwork bool) string {
	ctx, cancel := context.WithTimeout(parent, httpurl.TimeoutFor(d.baseURL, webDaemonProbeTimeout))
	defer cancel()
	transport, err := webDaemonBearerTransport(d, trustPrivateNetwork)
	if err != nil {
		return "down"
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	apiClient, err := generated.NewDefaultClient(d.baseURL, runtime.WithHTTPClient(boundedProbeDoer{client: client, limit: 16 << 10}))
	if err != nil {
		return "down"
	}
	result, _ := apiClient.InstanceWithResponse(ctx)
	if result == nil {
		return "down"
	}
	response := result.HTTPResponse
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		var instance struct {
			WebUIContractVersion string `json:"web_ui_contract_version"`
		}
		if err := json.Unmarshal(result.Body, &instance); err != nil ||
			instance.WebUIContractVersion != api.UISnapshotContractVersion {
			return "upgrade_required"
		}
		return "connected"
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return "auth_required"
	default:
		return "down"
	}
}

func (g *webDaemonGateway) proxy(d resolvedWebDaemon) (http.Handler, error) {
	key := strings.Join([]string{d.id, d.baseURL, d.token}, "\x00")
	g.mu.Lock()
	if cached := g.proxies[key]; cached != nil {
		g.mu.Unlock()
		return cached, nil
	}
	g.mu.Unlock()
	target, err := url.Parse(d.baseURL)
	if err != nil || target.Host == "" {
		return nil, errors.New("invalid daemon target")
	}
	transport, err := webDaemonBearerTransport(d, g.trustPrivateNetwork)
	if err != nil {
		return nil, err
	}
	reverse := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target)
			request.Out.Host = target.Host
			request.Out.Header = webDaemonOutboundHeaders(request.In.Header)
		},
		ModifyResponse: func(response *http.Response) error {
			if response.Request.URL.Path == "/api/v1/ui/snapshot" {
				values := response.Header.Values(snapshotTraceHeader)
				if timing := snapshotTimingFrom(response.Request.Context()); timing != nil && len(values) == 1 && validSnapshotTraceID(values[0]) {
					timing.upstreamTraceID = values[0]
				}
				response.Header.Del(snapshotTraceHeader)
				if started, ok := response.Request.Context().Value(snapshotProxyStartKey{}).(time.Time); ok {
					recordSnapshotPhase(response.Request.Context(), "upstream", started)
				}
				recordUpstreamSnapshotTimings(response.Request.Context(), response.Header.Values("Server-Timing"))
				response.Header.Del("Server-Timing")
			}
			response.Header.Del("Set-Cookie")
			response.Header.Del(daemonruntime.WebOriginHeader)
			response.Header.Del(daemonruntime.WebAuthenticationHeader)
			if response.StatusCode >= http.StatusMultipleChoices &&
				response.StatusCode < http.StatusBadRequest && response.StatusCode != http.StatusNotModified {
				return errWebDaemonRedirectForbidden
			}
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				body := []byte(`{"error":{"code":"daemon_auth_required"}}`)
				_ = response.Body.Close()
				response.StatusCode = http.StatusBadGateway
				response.Status = "502 Bad Gateway"
				response.Body = io.NopCloser(bytes.NewReader(body))
				response.ContentLength = int64(len(body))
				response.Header.Del("WWW-Authenticate")
				response.Header.Set("Content-Type", "application/json")
				response.Header.Set("Content-Length", strconv.Itoa(len(body)))
				return nil
			}
			if webDaemonCapabilityPath(response.Request.URL.Path) &&
				(response.StatusCode == http.StatusOK || response.StatusCode == http.StatusNotModified) {
				policy, _ := response.Request.Context().Value(webDaemonSourcePolicyKey{}).(webDaemonSourcePolicy)
				if upstreamETag := response.Header.Get("ETag"); upstreamETag != "" {
					response.Header.Set("ETag", encodeWebDaemonETag(upstreamETag, policy))
				}
				if response.StatusCode == http.StatusOK {
					if err := restrictWebDaemonCapabilities(response, policy); err != nil {
						return err
					}
				}
			}
			if response.Request.URL.Path == "/api/v1/embeddings/local" && response.StatusCode == http.StatusOK {
				administrator := localEmbeddingsAdministrator(response.Request.Context(), g.insecureReadonly, g.sessions)
				return restrictWebDaemonLocalEmbeddings(response, administrator)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			//nolint:gosec // G706: values are sanitized to single-line text before structured logging.
			slog.Warn("web daemon proxy failed",
				"daemon", webDaemonLogValue(d.id),
				"target", webDaemonLogValue(redactWebDaemonURL(d.baseURL)),
				"err", webDaemonLogValue(err.Error()),
			)
			if errors.Is(err, errWebDaemonRedirectForbidden) {
				writeWebDaemonError(w, http.StatusBadGateway, "daemon_redirect_forbidden")
				return
			}
			if errors.Is(err, errWebDaemonUpgradeRequired) {
				writeWebDaemonError(w, http.StatusBadGateway, "daemon_upgrade_required")
				return
			}
			writeWebDaemonError(w, http.StatusBadGateway, "daemon_unreachable")
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timeout := webDaemonProxyTimeout
		if isAttachmentTransfer(r) || isAttachmentLink(r) {
			timeout = attachmentProxyTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		ctx = context.WithValue(ctx, snapshotProxyStartKey{}, time.Now())
		reverse.ServeHTTP(w, r.WithContext(ctx))
	})
	g.mu.Lock()
	if cached := g.proxies[key]; cached != nil {
		g.mu.Unlock()
		return cached, nil
	}
	g.proxies[key] = handler
	g.mu.Unlock()
	return handler, nil
}

func webDaemonBearerTransport(d resolvedWebDaemon, trustPrivateNetwork bool) (http.RoundTripper, error) {
	policy := config.BearerPolicy{
		TrustPrivateNetwork: trustPrivateNetwork, AllowInsecurePlaintext: d.allowInsecure,
	}
	client := &http.Client{Transport: httpurl.TransportFor(d.baseURL)}
	if err := policy.ConfigureClient(client, d.baseURL, d.token); err != nil {
		return nil, err
	}
	return client.Transport, nil
}

func webDaemonCapabilityPath(path string) bool {
	return path == "/api/v1/ui/snapshot" || path == "/api/v1/ui/references"
}

type snapshotProxyStartKey struct{}

func restrictWebDaemonCapabilities(response *http.Response, policy webDaemonSourcePolicy) error {
	started := time.Now()
	body, err := io.ReadAll(response.Body)
	if response.Request.URL.Path == "/api/v1/ui/snapshot" {
		recordSnapshotPhase(response.Request.Context(), "body", started)
	}
	if err != nil {
		return fmt.Errorf("read daemon capability response: %w", err)
	}
	_ = response.Body.Close()
	started = time.Now()
	if response.Request.URL.Path == "/api/v1/ui/snapshot" {
		defer recordSnapshotPhase(response.Request.Context(), "rewrite", started)
	}
	var envelope map[string]jsontext.Value
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode daemon capability response: %w", err)
	}
	if envelope == nil {
		return errors.New("decode daemon capability response: expected object")
	}
	var contractVersion string
	if err := json.Unmarshal(envelope["contract_version"], &contractVersion); err != nil ||
		contractVersion != api.UISnapshotContractVersion {
		return errWebDaemonUpgradeRequired
	}
	var capabilities api.UICapabilities
	if err := json.Unmarshal(envelope["capabilities"], &capabilities); err != nil {
		return fmt.Errorf("decode daemon capabilities: %w", err)
	}
	actorPolicy, compatible := webDaemonEffectiveActorPolicy(capabilities.ActorPolicy, policy.actorPolicy)
	capabilities.Writable = capabilities.Writable && policy.writable && compatible
	capabilities.Updates = "poll"
	capabilities.ActorPolicy = actorPolicy
	// Target credentials stay server-side and may not upgrade the source
	// browser into a token-audit principal.
	capabilities.TokenAuditRead = false
	capabilities.AccessAdmin = false
	capabilities.DaemonSettings = false
	encodedCapabilities, err := json.Marshal(capabilities)
	if err != nil {
		return fmt.Errorf("encode daemon capabilities: %w", err)
	}
	envelope["capabilities"] = encodedCapabilities
	body, err = json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("encode daemon capability response: %w", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// restrictWebDaemonLocalEmbeddings applies the source viewer's authority to
// a target's setup status. The target answered with the catalog credential, so
// its can_change and owner-only details describe that credential, not the
// browser. Remote setup is never changeable through the gateway. CanTurnOff
// stays as state, so the viewer still sees search by meaning as on.
func restrictWebDaemonLocalEmbeddings(response *http.Response, administrator bool) error {
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("read daemon embeddings response: %w", err)
	}
	_ = response.Body.Close()
	var status api.LocalEmbeddingsStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return fmt.Errorf("decode daemon embeddings response: %w", err)
	}
	status.CanChange = false
	status.CanRestart = false
	status.Endpoint, status.Model, status.Dimensions = "", "", 0
	if !administrator {
		redactLocalEmbeddingsStatus(&status)
	}
	body, err = json.Marshal(status)
	if err != nil {
		return fmt.Errorf("encode daemon embeddings response: %w", err)
	}
	response.Header.Del("ETag")
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func encodeWebDaemonETag(upstream string, policy webDaemonSourcePolicy) string {
	mode := "ro"
	if policy.writable {
		mode = "rw"
	}
	mode += "-" + policy.actorPolicy
	return `"kata-daemon-` + mode + `-` + base64.RawURLEncoding.EncodeToString([]byte(upstream)) + `"`
}

func decodeWebDaemonETag(value string, policy webDaemonSourcePolicy) (string, bool) {
	mode := "ro"
	if policy.writable {
		mode = "rw"
	}
	mode += "-" + policy.actorPolicy
	prefix := `"kata-daemon-` + mode + `-`
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		return "", false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`)
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	return string(decoded), true
}

func stripWebDaemonBrowserCredentials(headers http.Header) {
	for _, name := range []string{
		"Authorization", "Cookie", "Origin", webSessionHeader, webCSRFHeader,
		webDaemonHeaderName, "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	} {
		headers.Del(name)
	}
}

func webDaemonOutboundHeaders(in http.Header) http.Header {
	out := make(http.Header)
	for _, name := range []string{
		"Accept", "Content-Type", "Idempotency-Key", "If-Match", "If-None-Match", "X-Kata-Surface",
	} {
		if values := in.Values(name); len(values) > 0 {
			out[name] = append([]string(nil), values...)
		}
	}
	return out
}

func webDaemonProxyRequestAllowed(r *http.Request, path string) bool {
	if path == "/api/v1/daemon/settings" {
		return false
	}
	if path == "/api/v1/embeddings/local/restart" {
		return false
	}
	if path == "/api/v1/embeddings/local" {
		return r.Method == http.MethodGet
	}
	// Project sync status is a source-origin read. Target credentials must not
	// expose federation topology through the ordinary SPA gateway.
	if strings.Contains(path, "/federation/") {
		return false
	}
	if strings.HasPrefix(path, webDaemonProxyPrefix) {
		return false
	}
	// The roster and browser telemetry belong to the daemon serving the page.
	if path == "/api/v1/ui/daemons" || path == "/api/v1/ui/telemetry" || path == "/api/v1/ui/github-import" || path == "/api/v1/ui/folders" {
		return false
	}
	if (path == pathPing || path == pathHealth) && r.Method == http.MethodGet {
		return true
	}
	if path == "/api/v1/projects/resolve" && r.Method == http.MethodPost {
		return true
	}
	request := &http.Request{Method: r.Method, URL: &url.URL{Path: path, RawQuery: r.URL.RawQuery}}
	return webLocalSPARequestAllowed(request)
}

func writeWebDaemonError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	payload := struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}{}
	payload.Error.Code = code
	_ = json.MarshalWrite(w, payload)
}

// boundedProbeDoer retains probe body limits before generated response parsing.
type boundedProbeDoer struct {
	client *http.Client
	limit  int64
}

func (d boundedProbeDoer) Do(ctx context.Context, request *http.Request) (*http.Response, error) {
	response, err := d.client.Do(request.WithContext(ctx)) //nolint:gosec // G704: generated probes use operator-configured daemon targets and their validated transports.
	if err != nil {
		return nil, err
	}
	limit := d.limit
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		limit = 16 << 10
	}
	response.Body = boundedProbeBody{Reader: io.LimitReader(response.Body, limit), Closer: response.Body}
	return response, nil
}

type boundedProbeBody struct {
	io.Reader
	io.Closer
}
