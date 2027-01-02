package httpd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/config"
)

// WebEndpointOptions describes the daemon transport and browser-specific
// settings needed to select the browser listener.
type WebEndpointOptions struct {
	NamespaceID string
	DataDir     string
	GOOS        string
	Daemon      kitdaemon.Endpoint
	Config      config.WebConfig
}

// WebEndpoint is either a browser-owned listener or the daemon's shared TCP
// listener. Listener is nil when Shared is true.
type WebEndpoint struct {
	Endpoint     kitdaemon.Endpoint
	Listener     net.Listener
	Origin       string
	OriginStable bool
	Shared       bool
	// LocalOrigin marks an Origin hostname the operator declared local to this
	// computer in [web].local_hostnames.
	LocalOrigin bool
}

func authAllowsLocalSession(auth config.AuthConfig) bool {
	return !auth.RequireTokenIdentity && strings.TrimSpace(auth.Proxy.TrustedActorHeader) == "" &&
		len(auth.Proxy.TrustedProxyListeners) == 0
}

// AllowsLocalSession reports whether this endpoint uses the direct, owner-local
// loopback trust boundary for ordinary browser UI access.
func (e WebEndpoint) AllowsLocalSession(auth config.AuthConfig) bool {
	if !authAllowsLocalSession(auth) {
		return false
	}
	endpointHost, _, err := net.SplitHostPort(e.Endpoint.Address)
	if err != nil || !isLoopbackHost(endpointHost) {
		return false
	}
	origin, err := url.Parse(e.Origin)
	if err != nil {
		return false
	}
	return (origin.Scheme == "http" || origin.Scheme == "https") &&
		(e.LocalOrigin || isLoopbackHost(origin.Hostname()))
}

// AllowsTrustedProxySession reports whether the browser listener itself is a
// configured trusted-proxy listener and can exchange its attributed principal
// for a tab-scoped browser session.
func (e WebEndpoint) AllowsTrustedProxySession(auth config.AuthConfig) bool {
	if strings.TrimSpace(auth.Proxy.TrustedActorHeader) == "" ||
		e.Endpoint.Network != kitdaemon.NetworkTCP {
		return false
	}
	endpointAddress := canonicalTCPListenerAddress(e.Endpoint.Address)
	if endpointAddress == "" || !specificTCPListener(endpointAddress) {
		return false
	}
	for _, listener := range auth.Proxy.TrustedProxyListeners {
		if normalizeListenerEntry(listener) == endpointAddress {
			return true
		}
	}
	return false
}

func canonicalTCPListenerAddress(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return ""
	}
	zone := ""
	if zoneIndex := strings.LastIndexByte(host, '%'); zoneIndex >= 0 {
		zone = host[zoneIndex+1:]
		host = host[:zoneIndex]
		if zone == "" || strings.Contains(host, "%") || !strings.Contains(host, ":") {
			return ""
		}
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() || (ip.To4() != nil && ip.To4().IsUnspecified()) {
		return ""
	}
	canonicalHost := ip.String()
	if zone != "" {
		canonicalHost += "%" + zone
	}
	return net.JoinHostPort(canonicalHost, strconv.Itoa(portNumber))
}

func specificTCPListener(address string) bool {
	return canonicalTCPListenerAddress(address) == address
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ResolveLocalWebEndpoint adds a direct browser listener when a shared
// network address cannot offer local sign-in.
func ResolveLocalWebEndpoint(ctx context.Context, options WebEndpointOptions, auth config.AuthConfig) (WebEndpoint, error) {
	host, _, err := net.SplitHostPort(options.Daemon.Address)
	if err != nil || isLoopbackHost(host) || options.Config.PublicOrigin != "" || !authAllowsLocalSession(auth) {
		return WebEndpoint{}, nil
	}
	// As on the shared TCP listener, [web].listen doesn't select this address.
	options.Config.Listen = ""
	return bindWebEndpoint(ctx, options, "local-web.port", new(net.ListenConfig).Listen)
}

// ResolveWebEndpoint binds the browser's secondary listener when the daemon
// transport cannot be shared. The returned listener belongs to the caller.
func ResolveWebEndpoint(ctx context.Context, options WebEndpointOptions) (WebEndpoint, error) {
	return resolveWebEndpoint(ctx, options, new(net.ListenConfig).Listen)
}

func resolveWebEndpoint(
	ctx context.Context,
	options WebEndpointOptions,
	listen func(context.Context, string, string) (net.Listener, error),
) (WebEndpoint, error) {
	if options.NamespaceID == "" {
		return WebEndpoint{}, errors.New("web endpoint: namespace identity is required")
	}
	if options.Daemon.Network == kitdaemon.NetworkTCP {
		if _, port, err := net.SplitHostPort(options.Daemon.Address); err != nil || port == "0" {
			return WebEndpoint{}, fmt.Errorf("web endpoint: shared daemon address must be concrete: %q", options.Daemon.Address)
		}
		origin := options.Config.PublicOrigin
		if origin == "" {
			origin = "http://" + options.Daemon.Address
		}
		return WebEndpoint{
			Endpoint:     options.Daemon,
			Origin:       origin,
			OriginStable: true,
			Shared:       true,
			LocalOrigin:  options.Config.HasLocalPublicOrigin(),
		}, nil
	}
	return bindWebEndpoint(ctx, options, "web.port", listen)
}

func bindWebEndpoint(ctx context.Context, options WebEndpointOptions, portFile string, listen func(context.Context, string, string) (net.Listener, error)) (WebEndpoint, error) {
	address := options.Config.Listen
	if address == "" {
		address = "127.0.0.1:0"
	}
	_, _, err := net.SplitHostPort(address)
	if err != nil {
		return WebEndpoint{}, fmt.Errorf("web endpoint: invalid listen address %q: %w", address, err)
	}

	var listener net.Listener
	if options.Config.PublicOrigin == "" {
		listener, err = ListenWithSavedPort(ctx, address, filepath.Join(options.DataDir, portFile), listen)
	} else {
		listener, err = listen(ctx, "tcp", address)
	}
	if err != nil {
		return WebEndpoint{}, fmt.Errorf("web endpoint: listen %q: %w", address, err)
	}
	actual := listener.Addr().String()
	origin := options.Config.PublicOrigin
	if origin == "" {
		origin = "http://" + actual
	}
	return WebEndpoint{
		Endpoint:     kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: actual},
		Listener:     listener,
		Origin:       origin,
		OriginStable: true,
		LocalOrigin:  options.Config.HasLocalPublicOrigin(),
	}, nil
}

// ListenWithSavedPort warns when kit has to abandon a saved browser address.
func ListenWithSavedPort(ctx context.Context, requested, portFile string, listen func(context.Context, string, string) (net.Listener, error)) (net.Listener, error) {
	return kitdaemon.ListenWithSavedPort(ctx, requested, portFile, func(ctx context.Context, network, address string) (net.Listener, error) {
		listener, err := listen(ctx, network, address)
		if err != nil && address != requested {
			slog.Warn("could not reuse saved browser address", "address", address, "error", err)
		}
		return listener, err
	})
}
