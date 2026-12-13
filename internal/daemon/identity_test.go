package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// TestActorFor_TrustedProxy verifies that a PrincipalTrustedProxy principal's
// Actor field is honored as the resolved actor, overriding any
// request-supplied actor string. The trusted-proxy header value is set by
// the listener-trust middleware and must win over client-claimed actors.
func TestActorFor_TrustedProxy(t *testing.T) {
	ctx := WithPrincipal(t.Context(), Principal{
		Kind:  PrincipalTrustedProxy,
		Actor: "proxy-user",
	})
	got := actorFor(ctx, "client-claim")
	assert.Equal(t, "proxy-user", got, "trusted-proxy principal wins over supplied actor")
}

// TestEnsureAttributedWriteAllowed_TrustedProxyAbsent locks the rejection
// contract for trusted-listener requests that did not carry the configured
// actor header. The error envelope must be 400 actor_header_required so
// clients can distinguish "trusted but unattributed" from generic 403s.
func TestEnsureAttributedWriteAllowed_TrustedProxyAbsent(t *testing.T) {
	ctx := WithPrincipal(t.Context(), Principal{
		Kind: PrincipalTrustedProxyAbsent,
	})
	err := ensureAttributedWriteAllowed(ctx)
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
	ctx := WithPrincipal(t.Context(), Principal{
		Kind:  PrincipalTrustedProxy,
		Actor: "proxy-user",
	})
	require.NoError(t, ensureAttributedWriteAllowed(ctx),
		"PrincipalTrustedProxy must be allowed to do attributed writes")
}

func TestPrincipalWebLocalAllowsOrdinaryWritesButNotTokenAdministration(t *testing.T) {
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal})
	require.NoError(t, ensureAttributedWriteAllowed(ctx))

	err := ensureTokenAdminAllowed(ctx)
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
			withOwnerLocalTransport(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = tuiBypassAllowed(r.Context(), "tui", "done")
			})).ServeHTTP(httptest.NewRecorder(), request)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCloseRequiresEvidenceMatchesEffectiveTUIBypass(t *testing.T) {
	ownerLocal := context.WithValue(t.Context(), ownerLocalTransportContextKey{}, true)
	require.False(t, closeRequiresEvidence(ownerLocal))
	require.True(t, closeRequiresEvidence(t.Context()))
	require.True(t, closeRequiresEvidence(WithPrincipal(ownerLocal, Principal{Kind: PrincipalDBToken})))
	require.True(t, closeRequiresEvidence(WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken})))
}

// A keyless daemon refuses a request from another computer before the claim
// runs, so the local-only rule is checked here rather than over HTTP.
func TestClaimHandoffNeedsAClaimFromThisComputer(t *testing.T) {
	d := openAuthTestDB(t)
	project, err := d.CreateProject(t.Context(), "a")
	require.NoError(t, err)
	cfg := ServerConfig{DB: d}
	ownerLocal := context.WithValue(t.Context(), ownerLocalTransportContextKey{}, true)

	actor, err := claimHandoffActor(ownerLocal, cfg, project.ID)
	require.NoError(t, err)
	require.Equal(t, webLocalActor, actor)

	actor, err = claimHandoffActor(t.Context(), cfg, project.ID)
	require.NoError(t, err)
	require.Empty(t, actor)
}

// sharedWakeStore stands for a store that several daemons can share.
type sharedWakeStore struct{ db.Storage }

func (sharedWakeStore) PublishFederationPollWake(context.Context, string) error { return nil }

func (sharedWakeStore) ListenFederationPollWake(ctx context.Context, _ func(), _ func(string)) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestClaimHandoffNeedsADatabaseOfItsOwn(t *testing.T) {
	d := openAuthTestDB(t)
	project, err := d.CreateProject(t.Context(), "a")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "hand me off", Author: "setup",
	})
	require.NoError(t, err)
	_, _, _, err = d.UpdateOwner(t.Context(), issue.ID, new("claude"), webLocalActor)
	require.NoError(t, err)
	cfg := ServerConfig{DB: sharedWakeStore{d}}
	ownerLocal := context.WithValue(t.Context(), ownerLocalTransportContextKey{}, true)

	actor, err := claimHandoffActor(ownerLocal, cfg, project.ID)
	require.NoError(t, err)
	require.Empty(t, actor)

	server := NewServer(cfg)
	t.Cleanup(func() { _ = server.Close() })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/claim", project.ID, issue.ShortID),
		strings.NewReader(`{"actor":"claude-code"}`))
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	require.Equalf(t, http.StatusConflict, response.Code, "response: %s", response.Body.String())
}

func TestCapabilityCloseRequirementDoesNotDependOnPrincipal(t *testing.T) {
	remote := t.Context()
	ownerLocal := context.WithValue(remote, ownerLocalTransportContextKey{}, true)

	require.True(t, instanceAuthInfo(remote, ServerConfig{}).CloseRequiresEvidence)
	require.True(t, effectiveUIPolicy(remote, ServerConfig{}, false).Capabilities.CloseRequiresEvidence)
	require.False(t, instanceAuthInfo(ownerLocal, ServerConfig{}).CloseRequiresEvidence)
	require.False(t, effectiveUIPolicy(ownerLocal, ServerConfig{}, false).Capabilities.CloseRequiresEvidence)
}
