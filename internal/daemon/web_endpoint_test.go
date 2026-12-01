package daemon

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	kitdaemon "go.kenn.io/kit/daemon"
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

func TestResolveWebEndpointReuseAddress(t *testing.T) {
	for _, tc := range []struct {
		name, listen, reuse, origin, wantAttempt string
	}{
		{"default", "", "127.0.0.1:12345", "", "127.0.0.1:12345"},
		{"expanded IPv6", "[0:0:0:0:0:0:0:1]:0", "[::1]:12345", "", "[0:0:0:0:0:0:0:1]:12345"},
		{"wildcard", "0.0.0.0:0", "[::]:12345", "", "0.0.0.0:12345"},
		{"explicit port", "127.0.0.1:12346", "127.0.0.1:12345", "", ""},
		{"public origin", "127.0.0.1:0", "127.0.0.1:12345", "https://example.com", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts []string
			listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			_, err = resolveWebEndpoint(WebEndpointOptions{NamespaceID: "example", Daemon: kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix}, Config: config.WebConfig{Listen: tc.listen, PublicOrigin: tc.origin}, ReuseAddress: tc.reuse}, func(_, address string) (net.Listener, error) {
				attempts = append(attempts, address)
				if tc.wantAttempt != "" && len(attempts) == 1 {
					return nil, errors.New("occupied")
				}
				return listener, nil
			})
			require.NoError(t, err)
			if tc.wantAttempt != "" {
				fallback := tc.listen
				if fallback == "" {
					fallback = "127.0.0.1:0"
				}
				require.Equal(t, []string{tc.wantAttempt, fallback}, attempts)
			} else {
				require.NotContains(t, attempts, tc.reuse)
			}
		})
	}
}

func TestResolveWebEndpointBindsReusedAddress(t *testing.T) {
	reserved, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	endpoint, err := ResolveWebEndpoint(WebEndpointOptions{NamespaceID: "example", Daemon: kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix}, ReuseAddress: address})
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.Listener.Close() })
	require.Equal(t, address, endpoint.Endpoint.Address)
	require.False(t, endpoint.OriginStable)
}
