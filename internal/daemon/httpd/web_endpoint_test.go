package httpd

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/config"
)

func TestResolveWebEndpointDefaultUsesAssignedPort(t *testing.T) {
	resolved, err := ResolveWebEndpoint(WebEndpointOptions{
		NamespaceID: "abc123def456",
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = resolved.Listener.Close() })

	host, port, err := net.SplitHostPort(resolved.Endpoint.Address)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", host)
	assert.NotEqual(t, "0", port)
	assert.Equal(t, "http://"+resolved.Endpoint.Address, resolved.Origin)
	assert.False(t, resolved.OriginStable)
	assert.False(t, resolved.Shared)
}

func TestPreferredRestartAddress(t *testing.T) {
	for _, tc := range []struct{ requested, previous, want string }{
		{"localhost:0", "127.0.0.1:12345", "localhost:12345"},
		{"localhost:9000", "127.0.0.1:12345", ""},
		{"localhost:0", "", ""},
	} {
		t.Run(tc.requested+"/"+tc.previous, func(t *testing.T) {
			assert.Equal(t, tc.want, PreferredRestartAddress(tc.requested, tc.previous))
		})
	}
}

func TestResolveWebEndpointRestartPort(t *testing.T) {
	options := WebEndpointOptions{NamespaceID: "example", Daemon: kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix}, ReuseAddr: "127.0.0.1:12345"}
	var addresses []string
	listen := func(_, address string) (net.Listener, error) {
		addresses = append(addresses, address)
		return nil, errors.New("stop")
	}
	_, err := resolveWebEndpoint(options, listen)
	require.Error(t, err)
	assert.Equal(t, []string{"127.0.0.1:12345", "127.0.0.1:0"}, addresses)
	addresses = nil
	options.Config.PublicOrigin = "https://daemon.example"
	_, err = resolveWebEndpoint(options, listen)
	require.Error(t, err)
	assert.Equal(t, []string{"127.0.0.1:0"}, addresses)
}

func TestResolveWebEndpointConfiguredZeroUsesAssignedPort(t *testing.T) {
	resolved, err := ResolveWebEndpoint(WebEndpointOptions{
		NamespaceID: "abc123def456",
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
		Config:      config.WebConfig{Listen: "127.0.0.1:0"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = resolved.Listener.Close() })

	_, port, err := net.SplitHostPort(resolved.Endpoint.Address)
	require.NoError(t, err)
	assert.NotEqual(t, "0", port)
	assert.Equal(t, "http://"+resolved.Endpoint.Address, resolved.Origin)
	assert.False(t, resolved.OriginStable)
	assert.False(t, resolved.Shared)
}

func TestResolveWebEndpointConfiguredPortCollisionFails(t *testing.T) {
	occupied, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	_, err = ResolveWebEndpoint(WebEndpointOptions{
		NamespaceID: "abc123def456",
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
		Config:      config.WebConfig{Listen: occupied.Addr().String()},
	})
	require.Error(t, err)
}

func TestResolveWebEndpointNonAddressErrorFails(t *testing.T) {
	want := errors.New("listener failed")
	_, err := resolveWebEndpoint(WebEndpointOptions{
		NamespaceID: "abc123def456",
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
	}, func(_, _ string) (net.Listener, error) {
		return nil, want
	})

	assert.ErrorIs(t, err, want)
}

func TestResolveWebEndpointSharesTCPListener(t *testing.T) {
	resolved, err := ResolveWebEndpoint(WebEndpointOptions{
		NamespaceID: "abc123def456",
		GOOS:        "windows",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:27123"},
		Config:      config.WebConfig{PublicOrigin: "https://daemon.example"},
	})
	require.NoError(t, err)

	assert.True(t, resolved.Shared)
	assert.Nil(t, resolved.Listener)
	assert.Equal(t, "https://daemon.example", resolved.Origin)
	assert.True(t, resolved.OriginStable)
}

func TestWebEndpointAllowsLocalSessionForDirectLoopback(t *testing.T) {
	loopback := WebEndpoint{
		Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:27123"},
		Origin:   "http://127.0.0.1:27123",
	}
	assert.True(t, loopback.AllowsLocalSession(config.AuthConfig{}))
	assert.True(t, loopback.AllowsLocalSession(config.AuthConfig{Token: "configured-token"}))
	assert.False(t, loopback.AllowsLocalSession(config.AuthConfig{RequireTokenIdentity: true}))
	assert.False(t, loopback.AllowsLocalSession(config.AuthConfig{
		Proxy: config.ProxyConfig{TrustedActorHeader: "X-Example-Actor"},
	}))

	proxied := loopback
	proxied.Origin = "https://daemon.example"
	assert.False(t, proxied.AllowsLocalSession(config.AuthConfig{}))

	privateNetwork := loopback
	privateNetwork.Endpoint.Address = "100.64.0.5:27123"
	privateNetwork.Origin = "http://100.64.0.5:27123"
	assert.False(t, privateNetwork.AllowsLocalSession(config.AuthConfig{}))
}

func TestWebEndpointAllowsTrustedProxySessionOnlyOnNamedListener(t *testing.T) {
	endpoint := WebEndpoint{
		Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "127.0.0.1:27123"},
		Origin:   "https://daemon.example",
	}
	assert.True(t, endpoint.AllowsTrustedProxySession(config.AuthConfig{Proxy: config.ProxyConfig{
		TrustedActorHeader:    "X-Kata-Actor",
		TrustedProxyListeners: []string{"127.0.0.1:27123"},
	}}))
	assert.False(t, endpoint.AllowsTrustedProxySession(config.AuthConfig{Proxy: config.ProxyConfig{
		TrustedActorHeader:    "X-Kata-Actor",
		TrustedProxyListeners: []string{"127.0.0.1:27124"},
	}}))
}

func TestWebEndpointMatchesExpandedIPv6ListenerToCanonicalTrustedEntry(t *testing.T) {
	endpoint := WebEndpoint{
		Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "[fd00:0:0:0:0:0:0:5]:27123"},
		Origin:   "https://daemon.example",
	}
	assert.True(t, endpoint.AllowsTrustedProxySession(config.AuthConfig{Proxy: config.ProxyConfig{
		TrustedActorHeader:    "X-Kata-Actor",
		TrustedProxyListeners: []string{"[fd00::5]:27123"},
	}}))
}

func TestWebEndpointDoesNotTreatWildcardAsTrustedProxyListener(t *testing.T) {
	endpoint := WebEndpoint{
		Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "0.0.0.0:27123"},
		Origin:   "https://daemon.example",
	}
	assert.False(t, endpoint.AllowsTrustedProxySession(config.AuthConfig{Proxy: config.ProxyConfig{
		TrustedActorHeader:    "X-Kata-Actor",
		TrustedProxyListeners: []string{"0.0.0.0:27123"},
	}}))
}

func TestWebEndpointRequiresCanonicalTrustedProxyListenerAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:027123", "[2001:0db8::1]:27123"} {
		t.Run(address, func(t *testing.T) {
			endpoint := WebEndpoint{
				Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: address},
				Origin:   "https://daemon.example",
			}
			assert.False(t, endpoint.AllowsTrustedProxySession(config.AuthConfig{Proxy: config.ProxyConfig{
				TrustedActorHeader:    "X-Kata-Actor",
				TrustedProxyListeners: []string{address},
			}}))
		})
	}
}

func TestResolveLocalWebEndpoint(t *testing.T) {
	shared := WebEndpoint{Shared: true, Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: "100.64.0.5:7777"}}
	loopback := shared
	loopback.Endpoint.Address = "127.0.0.1:7777"
	for _, tc := range []struct {
		name         string
		endpoint     WebEndpoint
		auth         config.AuthConfig
		publicOrigin string
		want         bool
	}{
		{name: "private network", endpoint: shared, auth: config.AuthConfig{Token: "example-token"}, want: true},
		{name: "loopback", endpoint: loopback},
		{name: "dedicated browser", endpoint: WebEndpoint{Endpoint: kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix}}},
		{name: "token identity", endpoint: shared, auth: config.AuthConfig{RequireTokenIdentity: true}},
		{name: "proxy", endpoint: shared, auth: config.AuthConfig{Proxy: config.ProxyConfig{TrustedActorHeader: "X-Example-Actor"}}},
		{name: "public origin", endpoint: shared, publicOrigin: "https://daemon.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := WebEndpointOptions{NamespaceID: "example", Config: config.WebConfig{PublicOrigin: tc.publicOrigin}}
			local, err := ResolveLocalWebEndpoint(tc.endpoint, options, tc.auth)
			require.NoError(t, err)
			if !tc.want {
				assert.Empty(t, local)
				return
			}
			require.NotNil(t, local.Listener)
			defer func() { _ = local.Listener.Close() }()
			assert.True(t, local.AllowsLocalSession(tc.auth))
			assert.False(t, local.OriginStable)
		})
	}
}
