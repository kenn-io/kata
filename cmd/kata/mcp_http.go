package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/lifecycle"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/mcpdiscovery"
	"go.kenn.io/kata/internal/mcpicon"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"
)

func resolveMCPHTTPToken(address, tokenFile, tokenEnv string, trustPrivateNetwork bool) (string, error) {
	address = strings.TrimSpace(address)
	tokenFile = strings.TrimSpace(tokenFile)
	tokenEnv = strings.TrimSpace(tokenEnv)
	if address == "" {
		if tokenFile != "" {
			return "", errors.New("--http-token-file requires --http")
		}
		if tokenEnv != "" {
			return "", errors.New("--http-token-env requires --http")
		}
		if trustPrivateNetwork {
			return "", errors.New("--trust-private-network requires --http")
		}
		return "", nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("invalid --http address %q: expected host:port", address)
	}

	token, _, err := config.ResolveSecret("", tokenFile, tokenEnv)
	if err != nil {
		if tokenFile != "" {
			return "", fmt.Errorf("--http-token-file: %w", err)
		}
		return "", fmt.Errorf("--http-token-env: %w", err)
	}
	if token == "" {
		return "", errors.New("--http listeners require --http-token-file or --http-token-env")
	}
	if mcpHTTPHostRequiresToken(host) {
		if !trustPrivateNetwork {
			return "", errors.New("non-loopback --http listeners require --trust-private-network")
		}
		if !mcpHTTPHostAllowsTrustedPrivateNetwork(host) {
			return "", fmt.Errorf("non-loopback --http address %q must use a non-public IP or wildcard bind", address)
		}
	}
	return token, nil
}

func mcpHTTPHostRequiresToken(host string) bool {
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback()
	}
	return true
}

func mcpHTTPHostAllowsTrustedPrivateNetwork(host string) bool {
	if host == "" {
		return true
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	address = address.Unmap()
	return address.IsUnspecified() || address.IsPrivate() || address.IsLinkLocalUnicast() ||
		mcpHTTPCGNATPrefix.Contains(address)
}

var mcpHTTPCGNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

var mcpHTTPComponents = fx.Options(
	fx.Provide(
		provideMCPHTTPDiscovery,
		provideMCPHTTPListener,
		provideMCPHTTPPublication,
		provideMCPHTTPServer,
	),
	fx.Invoke(serveMCPHTTP),
)

// mcpHTTPDiscovery is where the listener is advertised to local clients and
// the daemon those clients reach through it.
type mcpHTTPDiscovery struct {
	directory  string
	backendURL string
}

func provideMCPHTTPDiscovery(d mcpDaemon) (mcpHTTPDiscovery, error) {
	home, err := config.KataHome()
	if err != nil {
		return mcpHTTPDiscovery{}, err
	}
	backendURL := d.resolved.BaseURL
	if d.resolved.Network == "unix" {
		backendURL = "unix://" + d.resolved.UnixSocket
	}
	return mcpHTTPDiscovery{directory: filepath.Join(home, "mcp"), backendURL: backendURL}, nil
}

// mcpHTTPListener is the bound listener and the authority clients use to
// reach it. checkHost is set when requests must name that authority.
type mcpHTTPListener struct {
	listener  net.Listener
	authority string
	checkHost bool
}

// The servers parameter orders the steps: nothing listens for a server that
// failed to build.
func provideMCPHTTPListener(launch mcpLaunch, life *mcpLifetime, _ mcpServers, lc fx.Lifecycle) (mcpHTTPListener, error) {
	listener, err := new(net.ListenConfig).Listen(life.ctx, "tcp", strings.TrimSpace(launch.httpAddress))
	if err != nil {
		return mcpHTTPListener{}, fmt.Errorf("listen for MCP HTTP: %w", err)
	}
	closeOnStop(lc, listener.Close)
	result := mcpHTTPListener{listener: listener, authority: listener.Addr().String()}
	configuredHost, _, err := net.SplitHostPort(strings.TrimSpace(launch.httpAddress))
	if err != nil {
		return mcpHTTPListener{}, fmt.Errorf("resolve MCP HTTP authority: %w", err)
	}
	if !mcpHTTPHostRequiresToken(configuredHost) {
		result.authority, err = mcpHTTPConfiguredAuthority(launch.httpAddress, listener.Addr())
		if err != nil {
			return mcpHTTPListener{}, err
		}
		result.checkHost = true
	}
	return result, nil
}

// mcpHTTPPublication is the listener's record in the discovery directory.
// withdraw removes it and is safe to call more than once.
type mcpHTTPPublication struct{ withdraw func() error }

func provideMCPHTTPPublication(
	discovery mcpHTTPDiscovery, listener mcpHTTPListener, launch mcpLaunch, lc fx.Lifecycle,
) (mcpHTTPPublication, error) {
	cleanup, err := mcpdiscovery.Publish(discovery.directory, listener.authority, launch.httpToken, discovery.backendURL)
	if err != nil {
		return mcpHTTPPublication{}, err
	}
	withdraw := sync.OnceValue(cleanup)
	lc.Append(fx.StopHook(withdraw))
	return mcpHTTPPublication{withdraw: withdraw}, nil
}

func provideMCPHTTPServer(
	launch mcpLaunch, life *mcpLifetime, d mcpDaemon, servers mcpServers, listener mcpHTTPListener,
) *http.Server {
	mux := http.NewServeMux()
	mcpicon.RegisterRoutes(mux)
	// The 2026-07-28 path serves Events; legacy sessions do not.
	mcpHandler := http.NewCrossOriginProtection().Handler(mcpserver.NewHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return servers.legacy },
		func(*http.Request) *sdkmcp.Server { return servers.current },
		mcpserver.HTTPOptions{},
	))
	mux.Handle("/mcp", requireMCPHTTPBearer(launch.httpToken, mcpHandler))
	mux.HandleFunc("/healthz", serveMCPHTTPHealth)
	var handler http.Handler = mux
	if listener.checkHost {
		handler = requireMCPHTTPHost(listener.authority, handler)
	}
	requestContext := d.bind(life.ctx)
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Requests end when shutdown begins: serving cancels the lifetime
		// before it waits for them.
		BaseContext: func(net.Listener) context.Context { return requestContext },
	}
}

type mcpHTTPServeParams struct {
	fx.In
	Lifecycle fx.Lifecycle
	Shutdown  fx.Shutdowner
	Launch    mcpLaunch
	Life      *mcpLifetime
	// Publication precedes Listener so the discovery directory is resolved
	// before anything listens.
	Publication mcpHTTPPublication
	Listener    mcpHTTPListener
	Server      *http.Server
}

// serveMCPHTTP serves the listener once every component is built. A listener
// that stops serving on its own stops the application. The stop hook ends
// request contexts, stops accepting, and waits for in-flight requests until
// the shutdown deadline.
func serveMCPHTTP(in mcpHTTPServeParams) {
	workers := lifecycle.NewWorkers()
	var serveErr error
	in.Lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			if _, err := fmt.Fprintf(in.Launch.stderr, "kata mcp: listening on http://%s/mcp\n", in.Listener.authority); err != nil {
				return fmt.Errorf("report MCP HTTP listener: %w", err)
			}
			workers.Go("MCP HTTP listener", func() {
				serveErr = in.Server.Serve(in.Listener.listener)
				_ = in.Shutdown.Shutdown()
			})
			return nil
		},
		OnStop: func(ctx context.Context) error {
			in.Life.cancel()
			// Stop advertising before draining: handlers that outlive the
			// deadline must not leave a record pointing at a stopped server. The
			// publication's own stop hook reports the result.
			_ = in.Publication.withdraw()
			shutdownErr := in.Server.Shutdown(ctx)
			// Serve returns as soon as Shutdown closes the listener, before
			// the handlers drain, so this wait needs no deadline of its own.
			_ = workers.Wait(context.WithoutCancel(ctx))
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				if shutdownErr != nil {
					return fmt.Errorf("serve MCP HTTP: %w (shutdown also failed: %v)", serveErr, shutdownErr)
				}
				return fmt.Errorf("serve MCP HTTP: %w", serveErr)
			}
			if shutdownErr != nil {
				return fmt.Errorf("shut down MCP HTTP: %w", shutdownErr)
			}
			return nil
		},
	})
}

func mcpHTTPConfiguredAuthority(address string, listenerAddress net.Addr) (string, error) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return "", fmt.Errorf("resolve configured MCP HTTP authority: %w", err)
	}
	_, port, err := net.SplitHostPort(listenerAddress.String())
	if err != nil {
		return "", fmt.Errorf("resolve listening MCP HTTP authority: %w", err)
	}
	return net.JoinHostPort(host, port), nil
}

func requireMCPHTTPHost(authority string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !sameMCPHTTPAuthority(request.Host, authority) {
			http.Error(writer, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func sameMCPHTTPAuthority(left, right string) bool {
	leftHost, leftPort, ok := splitMCPHTTPAuthority(left)
	if !ok {
		return false
	}
	rightHost, rightPort, ok := splitMCPHTTPAuthority(right)
	if !ok || leftPort != rightPort {
		return false
	}
	leftIP, leftErr := netip.ParseAddr(leftHost)
	rightIP, rightErr := netip.ParseAddr(rightHost)
	if leftErr == nil || rightErr == nil {
		return leftErr == nil && rightErr == nil && leftIP.Unmap() == rightIP.Unmap()
	}
	return strings.EqualFold(leftHost, rightHost)
}

func splitMCPHTTPAuthority(authority string) (string, string, bool) {
	host, port, err := net.SplitHostPort(authority)
	if err == nil {
		return host, port, host != "" && port != ""
	}
	if authority == "" || strings.Contains(authority, ":") {
		return "", "", false
	}
	return authority, "80", true
}

func requireMCPHTTPBearer(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		presented, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(presented), []byte(token)) != 1 {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(writer, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func serveMCPHTTPHealth(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.Header().Set("Allow", "GET, HEAD")
		http.Error(writer, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	if request.Method == http.MethodGet {
		_, _ = io.WriteString(writer, "ok\n")
	}
}
