package daemon

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

// TestActorFor_TrustedProxy verifies that a PrincipalTrustedProxy principal's
// Actor field is honored as the resolved actor, overriding any
// request-supplied actor string. The trusted-proxy header value is set by
// the listener-trust middleware and must win over client-claimed actors.
func TestActorFor_TrustedProxy(t *testing.T) {
	ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind:  httpd.PrincipalTrustedProxy,
		Actor: "proxy-user",
	})
	got := httpd.ActorFor(ctx, "client-claim")
	assert.Equal(t, "proxy-user", got, "trusted-proxy principal wins over supplied actor")
}

// TestEnsureAttributedWriteAllowed_TrustedProxyAbsent locks the rejection
// contract for trusted-listener requests that did not carry the configured
// actor header. The error envelope must be 400 actor_header_required so
// clients can distinguish "trusted but unattributed" from generic 403s.
func TestEnsureAttributedWriteAllowed_TrustedProxyAbsent(t *testing.T) {
	ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind: httpd.PrincipalTrustedProxyAbsent,
	})
	err := httpd.EnsureAttributedWriteAllowed(ctx)
	require.Error(t, err)

	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.Equal(t, "actor_header_required", apiErr.Code)
}

// TestEnsureAttributedWriteAllowed_TrustedProxyAllowed confirms the positive
// path: when the trusted-proxy middleware sets a PrincipalTrustedProxy with
// an Actor value, attributed writes proceed.
func TestEnsureAttributedWriteAllowed_TrustedProxyAllowed(t *testing.T) {
	ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind:  httpd.PrincipalTrustedProxy,
		Actor: "proxy-user",
	})
	require.NoError(t, httpd.EnsureAttributedWriteAllowed(ctx),
		"PrincipalTrustedProxy must be allowed to do attributed writes")
}

func TestPrincipalWebLocalAllowsOrdinaryWritesButNotTokenAdministration(t *testing.T) {
	ctx := httpd.WithPrincipal(t.Context(), httpd.Principal{Kind: httpd.PrincipalWebLocal})
	require.NoError(t, httpd.EnsureAttributedWriteAllowed(ctx))

	err := httpd.EnsureTokenAdminAllowed(ctx)
	require.Error(t, err)
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 403, apiErr.Status)
	assert.Equal(t, "token_admin_forbidden", apiErr.Code)
}

func TestTUIBypassAllowed_RequiresOwnerLocalTransport(t *testing.T) {
	tests := []struct {
		name       string
		addr       net.Addr
		remoteAddr string
		headers    map[string]string
		want       bool
	}{
		{
			name: "unix socket",
			addr: &net.UnixAddr{Name: "/run/user/1000/kata.sock", Net: "unix"},
			want: true,
		},
		{
			name:    "forwarded unix socket",
			addr:    &net.UnixAddr{Name: "/run/user/1000/kata.sock", Net: "unix"},
			headers: map[string]string{"Forwarded": "for=192.0.2.10"},
			want:    false,
		},
		{
			name:       "direct loopback TCP",
			addr:       &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777},
			remoteAddr: "127.0.0.1:40123",
			want:       true,
		},
		{
			name:       "non-loopback peer on loopback TCP",
			addr:       &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777},
			remoteAddr: "192.0.2.10:40123",
			want:       false,
		},
		{
			name:       "forwarded loopback TCP",
			addr:       &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777},
			remoteAddr: "127.0.0.1:40123",
			headers:    map[string]string{"X-Forwarded-For": "192.0.2.10"},
			want:       false,
		},
		{
			name: "private network TCP",
			addr: &net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 7777},
			want: false,
		},
		{
			name: "missing transport metadata",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/actions/close", nil)
			request.RemoteAddr = tt.remoteAddr
			if tt.addr != nil {
				request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, tt.addr))
			}
			for name, value := range tt.headers {
				request.Header.Set(name, value)
			}

			var got bool
			httpd.WithOwnerLocalTransport(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = httpd.TUIBypassAllowed(r.Context(), "tui", "done")
			})).ServeHTTP(httptest.NewRecorder(), request)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCloseRequiresEvidenceMatchesEffectiveTUIBypass(t *testing.T) {
	ownerLocal := context.WithValue(t.Context(), httpd.OwnerLocalTransportContextKey{}, true)
	require.False(t, httpd.CloseRequiresEvidence(ownerLocal))
	require.True(t, httpd.CloseRequiresEvidence(t.Context()))
	require.True(t, httpd.CloseRequiresEvidence(httpd.WithPrincipal(ownerLocal, httpd.Principal{Kind: httpd.PrincipalDBToken})))
	require.True(t, httpd.CloseRequiresEvidence(httpd.WithPrincipal(t.Context(), httpd.Principal{Kind: httpd.PrincipalStaticToken})))
}

// The task page's name is this computer's user only on a daemon that
// authenticates no callers and does not share the project.
func TestClaimHandoffActor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*httpd.Config)
		remote    bool
		federated bool
		want      string
	}{
		{name: "local daemon", want: httpd.WebLocalActor},
		{name: "request from another computer", remote: true},
		{name: "shared token", configure: func(c *httpd.Config) { c.Auth.Token = "example-token" }},
		{name: "federated project", federated: true},
		{name: "host access", configure: func(c *httpd.Config) {
			c.HostAccess = struct{ httpd.HostAccessController }{}
		}},
		{name: "embedding application", configure: func(c *httpd.Config) { c.TrustCallerAuthentication = true }},
		{name: "trusted proxy", configure: func(c *httpd.Config) {
			c.Auth.Proxy.TrustedActorHeader = "X-Kata-Actor"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testfix.OpenStore(t)
			project, err := d.CreateProject(t.Context(), "a")
			require.NoError(t, err)
			if tc.federated {
				_, err = d.UpsertFederationBinding(t.Context(), db.FederationBinding{
					ProjectID: project.ID, Role: db.FederationRoleHub,
					HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
				})
				require.NoError(t, err)
			}
			cfg := httpd.Config{DB: d}
			if tc.configure != nil {
				tc.configure(&cfg)
			}
			ctx := t.Context()
			if !tc.remote {
				ctx = context.WithValue(ctx, httpd.OwnerLocalTransportContextKey{}, true)
			}

			actor, err := claimHandoffActor(ctx, cfg, project.ID)

			require.NoError(t, err)
			assert.Equal(t, tc.want, actor)
		})
	}
}

func TestCapabilityCloseRequirementDoesNotDependOnPrincipal(t *testing.T) {
	remote := t.Context()
	ownerLocal := context.WithValue(remote, httpd.OwnerLocalTransportContextKey{}, true)

	require.True(t, instanceAuthInfo(remote, httpd.Config{}).CloseRequiresEvidence)
	require.True(t, httpd.EffectiveUIPolicy(remote, httpd.Config{}, false).Capabilities.CloseRequiresEvidence)
	require.False(t, instanceAuthInfo(ownerLocal, httpd.Config{}).CloseRequiresEvidence)
	require.False(t, httpd.EffectiveUIPolicy(ownerLocal, httpd.Config{}, false).Capabilities.CloseRequiresEvidence)
}
