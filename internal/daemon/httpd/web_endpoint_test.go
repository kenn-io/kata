package httpd

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/config"
)

func TestResolveWebEndpointDefaultUsesAssignedPort(t *testing.T) {
	resolved, err := ResolveWebEndpoint(t.Context(), WebEndpointOptions{
		NamespaceID: "abc123def456",
		DataDir:     t.TempDir(),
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
	assert.True(t, resolved.OriginStable)
	assert.False(t, resolved.Shared)
}

func TestResolveWebEndpointSavedPort(t *testing.T) {
	options := WebEndpointOptions{NamespaceID: "example", Daemon: kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix}, DataDir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(options.DataDir, "web.port"), []byte("12345"), 0o600))
	var addresses []string
	listen := func(_ context.Context, _, address string) (net.Listener, error) {
		addresses = append(addresses, address)
		return nil, errors.New("stop")
	}
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	_, err := resolveWebEndpoint(t.Context(), options, listen)
	require.Error(t, err)
	assert.Equal(t, []string{"127.0.0.1:12345", "127.0.0.1:0"}, addresses)
	assert.Contains(t, logs.String(), "could not reuse")
	assert.Contains(t, logs.String(), "127.0.0.1:12345")
	addresses = nil
	options.Config.PublicOrigin = "https://daemon.example"
	_, err = resolveWebEndpoint(t.Context(), options, listen)
	require.Error(t, err)
	assert.Equal(t, []string{"127.0.0.1:0"}, addresses)
}

func TestBrowserEndpointReusesSavedPort(t *testing.T) {
	for _, portFile := range []string{"web.port", "local-web.port"} {
		t.Run(portFile, func(t *testing.T) {
			options := WebEndpointOptions{DataDir: t.TempDir()}
			// Keep the port reserved while the callback models successful binds.
			// Releasing it would let unrelated processes claim it between launches.
			reserved, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = reserved.Close() })
			var attempts []string
			listen := func(_ context.Context, network, address string) (net.Listener, error) {
				require.Equal(t, "tcp", network)
				attempts = append(attempts, address)
				return reserved, nil
			}
			first, err := bindWebEndpoint(t.Context(), options, portFile, listen)
			require.NoError(t, err)
			require.Equal(t, []string{"127.0.0.1:0"}, attempts)
			for range 2 {
				attempts = nil
				next, err := bindWebEndpoint(t.Context(), options, portFile, listen)
				require.NoError(t, err)
				require.Equal(t, []string{reserved.Addr().String()}, attempts)
				require.Equal(t, first.Origin, next.Origin)
			}
		})
	}
}

func TestResolveWebEndpointConfiguredPortCollisionFails(t *testing.T) {
	occupied, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	_, err = ResolveWebEndpoint(t.Context(), WebEndpointOptions{
		NamespaceID: "abc123def456",
		DataDir:     t.TempDir(),
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
		Config:      config.WebConfig{Listen: occupied.Addr().String()},
	})
	require.Error(t, err)
}

func TestResolveWebEndpointNonAddressErrorFails(t *testing.T) {
	want := errors.New("listener failed")
	_, err := resolveWebEndpoint(t.Context(), WebEndpointOptions{
		NamespaceID: "abc123def456",
		DataDir:     t.TempDir(),
		GOOS:        "linux",
		Daemon:      kitdaemon.Endpoint{Network: kitdaemon.NetworkUnix, Address: "/tmp/example.sock"},
	}, func(_ context.Context, _, _ string) (net.Listener, error) {
		return nil, want
	})

	assert.ErrorIs(t, err, want)
}

func TestResolveWebEndpointSharesTCPListener(t *testing.T) {
	resolved, err := ResolveWebEndpoint(t.Context(), WebEndpointOptions{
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
	const shared = "100.64.0.5:7777"
	for _, tc := range []struct {
		name         string
		address      string
		listen       string
		auth         config.AuthConfig
		publicOrigin string
		want         bool
	}{
		{name: "loopback", address: "127.0.0.1:7777"},
		{name: "ignore network web address", address: shared, listen: "0.0.0.0:0", auth: config.AuthConfig{Token: "example-token"}, want: true},
		{name: "token identity", address: shared, auth: config.AuthConfig{RequireTokenIdentity: true}},
		{name: "public origin", address: shared, publicOrigin: "https://daemon.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := WebEndpointOptions{
				DataDir: t.TempDir(),
				Daemon:  kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: tc.address},
				Config:  config.WebConfig{Listen: tc.listen, PublicOrigin: tc.publicOrigin},
			}
			local, err := ResolveLocalWebEndpoint(t.Context(), options, tc.auth)
			require.NoError(t, err)
			if !tc.want {
				assert.Empty(t, local)
				return
			}
			require.NotNil(t, local.Listener)
			defer func() { _ = local.Listener.Close() }()
			assert.True(t, local.AllowsLocalSession(tc.auth))
		})
	}
}
