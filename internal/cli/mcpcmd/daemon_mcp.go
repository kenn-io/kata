package mcpcmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/version"
	kataclient "go.kenn.io/kata/pkg/client"
)

// DaemonMCPUnavailableHandler logs why MCP could not start and answers every
// request with a 503 that points to the daemon log.
func DaemonMCPUnavailableHandler(err error) http.Handler {
	slog.Error("daemon MCP endpoint disabled", "err", err)
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"kata MCP endpoint unavailable; see daemon log"}`))
	})
}

// NewDaemonMCPHandler serves MCP from inside the daemon, through the daemon's
// own API. After stopping HTTP requests, call stop to cancel and join telemetry
// workers before closing the store or removing its data directory.
func NewDaemonMCPHandler(ctx context.Context, store db.Storage, cfg config.MCPConfig, token string, endpoint kitdaemon.Endpoint, auth config.AuthConfig) (handler http.Handler, stop context.CancelFunc, err error) {
	ctx, cancel := context.WithCancel(ctx)
	reporters := new(daemonMCPReporters)
	stop = func() {
		cancel()
		reporters.mu.Lock()
		reporters.stopped = true
		reporters.mu.Unlock()
		reporters.workers.Wait()
	}
	handler, err = newDaemonMCPHandler(ctx, store, cfg, token, endpoint, auth, reporters)
	if err != nil {
		stop()
		return nil, nil, err
	}
	return handler, stop, nil
}

// daemonMCPReporters keeps worker registration and shutdown ordered even if a
// request reaches the mount while it is stopping.
type daemonMCPReporters struct {
	mu      sync.Mutex
	stopped bool
	workers sync.WaitGroup
}

func (r *daemonMCPReporters) start(ctx context.Context, apiClient *kataclient.Client, target client.ResolvedDaemon, drain bool) (func(), context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil, func() {}
	}
	return startMCPAgentUseReporter(ctx, apiClient, target, drain, &r.workers)
}

func newDaemonMCPHandler(ctx context.Context, store db.Storage, cfg config.MCPConfig, token string, endpoint kitdaemon.Endpoint, auth config.AuthConfig, reporters *daemonMCPReporters) (http.Handler, error) {
	scope, err := daemonMCPScope(ctx, store, cfg)
	if err != nil {
		return nil, err
	}
	endpoint, err = DaemonMCPSelfEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if auth.RequireTokenIdentity {
		return newDaemonMCPIdentityHandler(ctx, store, cfg, scope, endpoint, auth, reporters)
	}
	resolved := client.ResolvedDaemon{
		Address: endpoint.Address, Network: endpoint.Network, BaseURL: endpoint.BaseURL(),
		Token: auth.Token, TrustPrivateNetwork: auth.TrustPrivateNetwork, Direct: true,
		AllowInsecure: auth.Token == "",
	}
	if endpoint.Network == "unix" {
		resolved.UnixSocket = endpoint.Address
	}
	httpClient, err := cli.HTTPClientForResolved(ctx, resolved)
	if err != nil {
		return nil, err
	}
	apiClient, longRunningClient, err := newMCPAPIClients(ctx, resolved, httpClient)
	if err != nil {
		return nil, err
	}
	observe, stopReporting := reporters.start(ctx, apiClient, resolved, false)
	// Token administration remains an explicit sidecar-only capability.
	admission := mcpserver.NewToolAdmission()
	transcriptConfig, _ := config.ReadCloseTranscriptConfig()
	newServer := func(events bool) (*sdkmcp.Server, error) {
		return mcpserver.New(mcpserver.Options{
			TranscriptConfig: transcriptConfig,
			Client:           apiClient, LongRunningClient: longRunningClient,
			Scope: scope, Actor: cfg.Actor, Version: version.Version,
			StartupSections: cfg.StartupSections, ObserveToolCall: observe,
			Events: events, Admission: admission,
		})
	}
	legacy, err := newServer(false)
	if err != nil {
		stopReporting()
		return nil, err
	}
	current, err := newServer(true)
	if err != nil {
		stopReporting()
		return nil, err
	}
	context.AfterFunc(ctx, stopReporting)
	// ApplyListenerPolicy owns the daemon mount's Host validation.
	handler := mcpserver.NewHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return legacy },
		func(*http.Request) *sdkmcp.Server { return current },
		mcpserver.HTTPOptions{DisableLocalhostProtection: true},
	)
	return requireMCPHTTPBearer(token, http.NewCrossOriginProtection().Handler(handler)), nil
}

func daemonMCPScope(ctx context.Context, store db.Storage, cfg config.MCPConfig) (*mcpserver.Scope, error) {
	if cfg.AllProjects {
		return mcpserver.NewAllScope(), nil
	}
	catalog, err := store.ListProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("[mcp] projects: %w", err)
	}
	projects := make([]mcpserver.ProjectIdentity, 0, len(catalog))
	for _, project := range catalog {
		projects = append(projects, mcpserver.ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	}
	scope, err := mcpserver.SelectAllowlistScope(projects, cfg.Projects)
	if err != nil {
		return nil, fmt.Errorf("[mcp] projects: %w", err)
	}
	return scope, nil
}

// DaemonMCPSelfEndpoint returns the address at which the daemon can call
// itself.
func DaemonMCPSelfEndpoint(endpoint kitdaemon.Endpoint) (kitdaemon.Endpoint, error) {
	if endpoint.Network == kitdaemon.NetworkUnix {
		return endpoint, nil
	}
	host, port, err := net.SplitHostPort(endpoint.Address)
	if err != nil {
		return kitdaemon.Endpoint{}, err
	}
	// A "tcp" wildcard listener is dual-stack; IPv4 loopback works even where ::1 is absent.
	if ip := net.ParseIP(host); host == "" || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	endpoint.Address = net.JoinHostPort(host, port)
	return endpoint, nil
}

// ResolveDaemonMCPStartup checks the MCP settings before the daemon starts and
// returns the bearer token.
func ResolveDaemonMCPStartup(ctx context.Context, cfg *config.DaemonConfig, endpoint kitdaemon.Endpoint) (string, error) {
	if !cfg.MCP.Enabled {
		return "", nil
	}
	self, err := DaemonMCPSelfEndpoint(endpoint)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cfg.Auth.Proxy.TrustedActorHeader) != "" {
		listener := self.Address
		if self.Network == kitdaemon.NetworkTCP {
			addr, err := net.ResolveTCPAddr("tcp", listener)
			if err != nil {
				return "", fmt.Errorf("resolve daemon MCP listener: %w", err)
			}
			listener = addr.String()
		}
		if httpd.TrustedProxyListener(listener, cfg.Auth.Proxy.TrustedProxyListeners) {
			return "", errors.New(`[mcp] enabled cannot be combined with [auth.proxy] trusted_actor_header: the daemon MCP endpoint's REST calls carry no proxy actor header; run "kata mcp serve --http" with REST access through a listener outside trusted_proxy_listeners or through the proxy that sets the actor header`)
		}
	}
	var token string
	// Per-person mode authenticates each caller's own token, so it ignores the
	// MCP actor and token settings.
	if !cfg.Auth.RequireTokenIdentity {
		cfg.MCP.Actor, _ = cli.ResolveActor(ctx, cfg.MCP.Actor, nil)
		cfg.MCP.Actor = strings.TrimSpace(cfg.MCP.Actor)
		if cfg.MCP.Actor == "" {
			return "", errors.New("[mcp]: kata actor is required")
		}
		var err error
		token, _, err = config.ResolveSecret("", cfg.MCP.TokenFile, cfg.MCP.TokenEnv)
		if err != nil {
			return "", fmt.Errorf("[mcp]: %w", err)
		}
		if token == "" {
			return "", errors.New("[mcp] enabled requires token_file or token_env")
		}
	}
	// An all-project mount carries daemon-wide authority, so it must be chosen explicitly.
	switch {
	case cfg.MCP.AllProjects && len(cfg.MCP.Projects) > 0:
		return "", errors.New("[mcp] projects and all_projects cannot both be set")
	case !cfg.MCP.AllProjects && len(cfg.MCP.Projects) == 0:
		return "", errors.New("[mcp] enabled requires projects or all_projects = true")
	}
	for i, section := range cfg.MCP.StartupSections {
		cfg.MCP.StartupSections[i] = strings.TrimSpace(section)
	}
	return token, nil
}
