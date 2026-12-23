package daemon

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testfix"
)

func TestBrowserSessionsRemainIndependentAcrossTabs(t *testing.T) {
	entropy := bytes.Join([][]byte{
		bytes.Repeat([]byte{0x61}, 32),
		bytes.Repeat([]byte{0x62}, 32),
		bytes.Repeat([]byte{0x63}, 32),
		bytes.Repeat([]byte{0x64}, 32),
		bytes.Repeat([]byte{0x65}, 32),
	}, nil)
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin:     "http://127.0.0.1:27123",
		InstanceID: "instance_a",
		Entropy:    bytes.NewReader(entropy),
		Writable:   true,
	})
	require.NoError(t, err)
	first, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/inbox")
	require.NoError(t, err)
	second, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/today")
	require.NoError(t, err)
	require.Equal(t, first.Cookie, second.Cookie)

	mux := http.NewServeMux()
	registerUISessionHandlers(mux, manager)
	policy := httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
	}
	handler := httpd.RequireBrowserSession(manager, policy, mux)
	logout := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "http://127.0.0.1:27123/api/v1/ui/session", nil)
	logout.AddCookie(manager.Cookie(first.Cookie))
	logout.Header.Set(httpd.WebSessionHeader, first.Session)
	logout.Header.Set(httpd.WebCSRFHeader, first.CSRF)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, logout)
	require.Equal(t, http.StatusNoContent, response.Code)
	assert.Empty(t, response.Header().Values("Set-Cookie"))

	_, err = manager.Authenticate(t.Context(), first.Cookie, first.Session)
	assert.ErrorIs(t, err, httpd.ErrWebSessionInvalid)
	_, err = manager.Authenticate(t.Context(), second.Cookie, second.Session)
	assert.NoError(t, err)
}

func TestEffectiveUIPolicyUsesBrowserSessionPrincipal(t *testing.T) {
	manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	cfg := httpd.Config{WebSessions: manager}

	bootstrap := httpd.EffectiveUIPolicy(httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind: httpd.PrincipalBootstrap,
	}), cfg, false)
	assert.False(t, bootstrap.Capabilities.Writable)

	local := httpd.EffectiveUIPolicy(httpd.WithPrincipal(t.Context(), httpd.Principal{
		Kind: httpd.PrincipalWebLocal,
	}), cfg, false)
	assert.True(t, local.Capabilities.Writable)
	assert.False(t, local.Capabilities.DaemonSettings)
	cfg.DaemonSettings = &daemonSettingsFixture{}
	local = httpd.EffectiveUIPolicy(httpd.WithPrincipal(t.Context(), httpd.Principal{Kind: httpd.PrincipalWebLocal}), cfg, false)
	assert.True(t, local.Capabilities.DaemonSettings)
	remote := httpd.EffectiveUIPolicy(httpd.WithPrincipal(t.Context(), httpd.Principal{Kind: httpd.PrincipalDBToken}), cfg, false)
	assert.False(t, remote.Capabilities.DaemonSettings)
}

func TestBrowserSessionLogoutInvalidatesPairAndHasNoRefresh(t *testing.T) {
	manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
	issued, err := manager.IssueSession(httpd.Principal{}, "/views/inbox")
	require.NoError(t, err)
	mux := http.NewServeMux()
	registerUISessionHandlers(mux, manager)
	mux.HandleFunc(http.MethodGet+" /api/v1/data", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	policy := httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
	}
	handler := httpd.RequireBrowserSession(manager, policy, mux)

	logout := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "http://127.0.0.1:27123/api/v1/ui/session", nil)
	logout.AddCookie(manager.Cookie(issued.Cookie))
	logout.Header.Set(httpd.WebSessionHeader, issued.Session)
	logout.Header.Set(httpd.WebCSRFHeader, issued.CSRF)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, logout)
	require.Equal(t, http.StatusNoContent, response.Code)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:27123/api/v1/data", nil)
	request.AddCookie(manager.Cookie(issued.Cookie))
	request.Header.Set(httpd.WebSessionHeader, issued.Session)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusUnauthorized, response.Code)

	refresh := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/ui/session/refresh", nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, refresh)
	assert.Equal(t, http.StatusNotFound, response.Code)
}

func TestBrowserSessionLogoutAllowsReadOnlyAndBootstrapPrincipals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		writable  bool
		principal httpd.Principal
	}{
		{name: "read only", principal: httpd.Principal{}},
		{name: "bootstrap", writable: true, principal: httpd.Principal{Kind: httpd.PrincipalBootstrap}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
				Origin: "http://127.0.0.1:27123", InstanceID: "instance_a", Writable: tc.writable, Updates: "sse",
			})
			require.NoError(t, err)
			issued, err := manager.IssueSession(tc.principal, "/views/inbox")
			require.NoError(t, err)
			mux := http.NewServeMux()
			registerUISessionHandlers(mux, manager)
			policy := httpd.ListenerPolicy{
				Kind: httpd.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
			}
			handler, err := httpd.ApplyListenerPolicy(httpd.RequireBrowserSession(manager, policy, mux), policy)
			require.NoError(t, err)

			request := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "http://127.0.0.1:27123/api/v1/ui/session", nil)
			request.AddCookie(manager.Cookie(issued.Cookie))
			request.Header.Set("Origin", policy.Origin)
			request.Header.Set(httpd.WebSessionHeader, issued.Session)
			request.Header.Set(httpd.WebCSRFHeader, issued.CSRF)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusNoContent, response.Code)
		})
	}
}

func TestBrowserEventStreamRevalidatesSessionAuthority(t *testing.T) {
	t.Run("logout", func(t *testing.T) {
		manager := newUISessionManager(t, "http://127.0.0.1:27123", "instance_a")
		issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		manager.Logout(issued.Session)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})

	t.Run("expiry", func(t *testing.T) {
		now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
			Origin:     "http://127.0.0.1:28123",
			InstanceID: "instance_b",
			Clock:      func() time.Time { return now },
			Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x68}, 32*20)),
			Writable:   true,
		})
		require.NoError(t, err)
		issued, err := manager.IssueSession(httpd.Principal{Kind: httpd.PrincipalWebLocal}, "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		now = now.Add(httpd.WebSessionTTL)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})

	t.Run("token revocation", func(t *testing.T) {
		store := testfix.OpenStore(t)
		token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
			PlaintextToken: "user-a-token",
			Actor:          "user-a",
			AdminActor:     db.BootstrapActor,
		})
		require.NoError(t, err)
		manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
			Origin:     "http://127.0.0.1:29123",
			InstanceID: "instance_c",
			Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x69}, 32*20)),
			Writable:   true,
			Auth:       config.AuthConfig{RequireTokenIdentity: true},
			DB:         store,
		})
		require.NoError(t, err)
		issued, err := manager.Login(t.Context(), "user-a-token", "/views/inbox")
		require.NoError(t, err)
		ctx := httpd.WithWebSessionRevalidation(t.Context(), manager, issued.Cookie, issued.Session)
		_, _, err = store.RevokeAPIToken(t.Context(), token.ID, db.BootstrapActor)
		require.NoError(t, err)
		assertStreamRejectsInvalidatedSession(ctx, t)
	})
}

func newUISessionManager(t *testing.T, origin, instance string) *httpd.WebSessionManager {
	t.Helper()
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin:     origin,
		InstanceID: instance,
		Entropy:    bytes.NewReader(bytes.Repeat([]byte{0x61}, 32*20)),
		Writable:   true,
		Updates:    "sse",
	})
	require.NoError(t, err)
	return manager
}

func assertStreamRejectsInvalidatedSession(ctx context.Context, t *testing.T) {
	t.Helper()
	response := httptest.NewRecorder()
	messages := make(chan httpd.StreamMsg, 1)
	messages <- httpd.StreamMsg{Kind: "reset", ResetID: 17}
	runLivePhase(ctx, livePhaseDeps{
		w: response, flusher: response, ch: messages,
	}, 0, 0)
	assert.Empty(t, response.Body.String())
}
