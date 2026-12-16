package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

func TestAuthMiddleware_NoTokenConfigured_AllRequestsPass(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "", InsecureReadonly: false})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_UnauthenticatedPrivateNetworkWrites_AllowsWritesAndEventStream(t *testing.T) {
	mw := requireBearer(authPolicy{AllowUnauthenticatedPrivateNetworkWrites: true})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusOK, rr.Code)

	rr = httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events/stream", nil)
	req.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_UnauthenticatedPrivateNetworkWrites_BlocksTokenAdmin(t *testing.T) {
	mw := requireBearer(authPolicy{AllowUnauthenticatedPrivateNetworkWrites: true})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, tc := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/api/v1/tokens"},
		{method: http.MethodPost, path: "/api/v1/tokens"},
		{method: http.MethodPost, path: "/api/v1/tokens/1/actions/revoke"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
			assert.Equal(t, http.StatusUnauthorized, rr.Code)
			assert.Contains(t, rr.Body.String(), `"auth_required"`)
			assert.Contains(t, rr.Body.String(), "token administration")
		})
	}
}

func TestAuthMiddleware_TokenConfigured_MissingHeader_401(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Contains(t, rr.Body.String(), `"auth_required"`)
	assert.Contains(t, rr.Body.String(), "Authorization bearer required")
	assert.NotContains(t, rr.Body.String(), "Bearer <token>")
}

func TestAuthMiddleware_TokenConfigured_WrongToken_403(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestAuthMiddleware_TokenConfigured_CorrectToken_OK(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer expected-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_IdentityModeDBTokenSetsPrincipal(t *testing.T) {
	d := openAuthTestDB(t)
	_, _, err := d.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "user-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := PrincipalFromContext(r.Context())
		require.True(t, ok)
		assert.Equal(t, PrincipalDBToken, principal.Kind)
		assert.Equal(t, "alice", principal.Actor)
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer user-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_IssueScopedTokenUsesExplicitRouteAllowlist(t *testing.T) {
	d := openAuthTestDB(t)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err := d.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "scoped-token",
		Actor:          "worker-a",
		AdminActor:     db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: "01HAAAAAAAAAAAAAAAAAAAAAAA",
			RootIssueUID: "01HBBBBBBBBBBBBBBBBBBBBBBB",
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)

	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{name: "instance", method: http.MethodGet, path: "/api/v1/instance", want: http.StatusNoContent},
		{name: "project catalog", method: http.MethodGet, path: "/api/v1/projects", want: http.StatusNoContent},
		{name: "claim next", method: http.MethodPost, path: "/api/v1/projects/1/ready/actions/claim", want: http.StatusNoContent},
		{name: "create child", method: http.MethodPost, path: "/api/v1/projects/1/issues", want: http.StatusNoContent},
		{name: "add attachment", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/attachments", want: http.StatusNoContent},
		{name: "link attachment", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/attachments/links", want: http.StatusNoContent},
		{name: "edit issue", method: http.MethodPatch, path: "/api/v1/projects/1/issues/abc4", want: http.StatusNoContent},
		{name: "swap labels", method: http.MethodPatch, path: "/api/v1/projects/1/issues/abc4/labels", want: http.StatusNoContent},
		{name: "link issues", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/links", want: http.StatusNoContent},
		{name: "renew lease", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/lease/actions/renew", want: http.StatusNoContent},
		{name: "stream activity", method: http.MethodGet, path: "/api/v1/events/stream", want: http.StatusNoContent},
		{name: "token administration", method: http.MethodGet, path: "/api/v1/tokens", want: http.StatusForbidden},
		{name: "project administration", method: http.MethodPatch, path: "/api/v1/projects/1", want: http.StatusForbidden},
		{name: "recurrence", method: http.MethodGet, path: "/api/v1/projects/1/recurrences", want: http.StatusForbidden},
		{name: "fleet cron jobs", method: http.MethodGet, path: "/api/v1/cron/jobs", want: http.StatusForbidden},
		{name: "fleet cron runs", method: http.MethodGet, path: "/api/v1/cron/runs", want: http.StatusForbidden},
		{name: "force release", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/lease/actions/force_release", want: http.StatusForbidden},
		{name: "delete issue", method: http.MethodPost, path: "/api/v1/projects/1/issues/abc4/actions/delete", want: http.StatusForbidden},
		{name: "unknown route", method: http.MethodGet, path: "/api/v1/future-surface", want: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer scoped-token")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			assert.Equal(t, tc.want, rr.Code)
			if tc.want == http.StatusForbidden {
				assert.Contains(t, rr.Body.String(), `"scoped_operation_forbidden"`)
				assert.NotContains(t, rr.Body.String(), tc.path)
			}
		})
	}
}

func TestAuthMiddleware_IdentityModeMissingBearer401(t *testing.T) {
	d := openAuthTestDB(t)
	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Contains(t, rr.Body.String(), `"auth_required"`)
	assert.Contains(t, rr.Body.String(), "Authorization bearer required")
	assert.NotContains(t, rr.Body.String(), "Bearer <token>")
}

func TestAuthMiddleware_IdentityModeUnknownToken403(t *testing.T) {
	d := openAuthTestDB(t)
	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer unknown-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Contains(t, rr.Body.String(), `"token_invalid"`)
}

func TestAuthMiddleware_IdentityModeTokenLookupError500(t *testing.T) {
	d := openAuthTestDB(t)
	_, err := d.ExecContext(t.Context(), `DROP TABLE api_tokens`)
	require.NoError(t, err)

	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer user-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Contains(t, rr.Body.String(), `"internal"`)
}

func TestAuthMiddleware_IdentityModeRevokedToken403(t *testing.T) {
	d := openAuthTestDB(t)
	tok, _, err := d.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "revoked-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, _, err = d.RevokeAPIToken(t.Context(), tok.ID, db.BootstrapActor)
	require.NoError(t, err)

	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer revoked-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Contains(t, rr.Body.String(), `"token_invalid"`)
}

func TestAuthMiddleware_IdentityModeBootstrapTokenSetsPrincipal(t *testing.T) {
	d := openAuthTestDB(t)
	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := PrincipalFromContext(r.Context())
		require.True(t, ok)
		assert.Equal(t, PrincipalBootstrap, principal.Kind)
		assert.Empty(t, principal.Actor)
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer bootstrap-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_IdentityModeBootstrapTokenReachesPostHandlers(t *testing.T) {
	d := openAuthTestDB(t)
	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/resolve", nil)
	req.Header.Set("Authorization", "Bearer bootstrap-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_IdentityModeBootstrapTokenCanAdminTokens(t *testing.T) {
	d := openAuthTestDB(t)
	mw := requireBearer(authPolicy{Token: "bootstrap-token", RequireTokenIdentity: true}, d)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/tokens", nil)
	req.Header.Set("Authorization", "Bearer bootstrap-token")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_InsecureReadonly_GETPasses_POSTAndSSERejected(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "", InsecureReadonly: true})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusOK, rr.Code)

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects", nil))
	assert.Equal(t, http.StatusUnauthorized, rr.Code)

	rr = httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/events/stream", nil)
	req.Header.Set("Accept", "text/event-stream")
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestAuthMiddleware_InsecureReadonly_TokenAdminGETRejected(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "", InsecureReadonly: true})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/tokens", nil))
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Contains(t, rr.Body.String(), `"auth_required"`)
}

func TestAuthMiddleware_UnauthenticatedPathsAlwaysPass(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, p := range []string{"/api/v1/ping", "/api/v1/health"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodGet, p, nil))
		assert.Equal(t, http.StatusOK, rr.Code, "unauthenticated path %s should pass", p)
	}
}

func TestAuthMiddleware_HealthValidatesAnExplicitBearer(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Contains(t, rr.Body.String(), `"auth_invalid"`)
}

func TestAuthMiddleware_KeylessHealthRejectsExplicitAuthorization(t *testing.T) {
	mw := requireBearer(authPolicy{})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, tc := range []struct {
		name   string
		header string
		status int
		code   string
	}{
		{name: "unknown bearer", header: "Bearer unknown-token", status: http.StatusForbidden, code: "token_invalid"},
		{name: "malformed scheme", header: "Basic dXNlcjpwYXNz", status: http.StatusUnauthorized, code: "auth_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, pathHealth, nil)
			req.Header.Set(authHeader, tc.header)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			assert.Equal(t, tc.status, rr.Code)
			assert.Contains(t, rr.Body.String(), `"`+tc.code+`"`)
		})
	}

	// Ordinary keyless requests keep their established local authority. The
	// credential-broker proxy relies on this path while forwarding a target
	// Authorization header through its self-authenticated handler.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set(authHeader, "Bearer target-token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
}

func TestAuthMiddleware_FederationTransportPathsBypassAdminBearer(t *testing.T) {
	mw := requireBearer(authPolicy{
		Token:                   "expected-token",
		SelfAuthenticatedRoutes: selfAuthenticatedRoutesForTest(t),
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))

	for _, tc := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/api/v1/projects/1/federation/events"},
		{method: http.MethodGet, path: "/api/v1/projects/1/federation/metadata"},
		{method: http.MethodPost, path: "/api/v1/projects/1/federation/events:ingest"},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
		assert.Equal(t, http.StatusAccepted, rr.Code, "%s %s should bypass daemon bearer middleware", tc.method, tc.path)
	}
}

func TestAuthMiddleware_FederationTransportBypassRequiresExactRouteAndMethod(t *testing.T) {
	mw := requireBearer(authPolicy{
		Token:                   "expected-token",
		SelfAuthenticatedRoutes: selfAuthenticatedRoutesForTest(t),
	})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))

	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{name: "wrong method for poll", method: http.MethodPost, path: "/api/v1/projects/1/federation/events"},
		{name: "wrong method for metadata", method: http.MethodPost, path: "/api/v1/projects/1/federation/metadata"},
		{name: "wrong method for ingest", method: http.MethodGet, path: "/api/v1/projects/1/federation/events:ingest"},
		{name: "extra suffix segment", method: http.MethodGet, path: "/api/v1/projects/1/federation/events/extra"},
		{name: "extra middle segment", method: http.MethodGet, path: "/api/v1/projects/1/setup/federation/events"},
		{name: "nonnumeric project id", method: http.MethodGet, path: "/api/v1/projects/not-a-number/federation/events"},
		{name: "admin enrollment setup", method: http.MethodPost, path: "/api/v1/federation/enrollments"},
		{name: "admin replica setup", method: http.MethodPost, path: "/api/v1/federation/replicas"},
		{name: "project federation enable", method: http.MethodPost, path: "/api/v1/projects/1/federation/enable"},
		{name: "project federation metadata", method: http.MethodGet, path: "/api/v1/projects/1/federation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
			assert.Equal(t, http.StatusUnauthorized, rr.Code, "%s %s should require daemon bearer", tc.method, tc.path)
		})
	}
}

func TestAuthMiddleware_FederationSetupRouteUsesAdminBearer(t *testing.T) {
	mw := requireBearer(authPolicy{Token: "expected-token"})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/federation/enrollments", nil))
	assert.Equal(t, http.StatusUnauthorized, rr.Code)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/federation/enrollments", nil)
	req.Header.Set("Authorization", "Bearer expected-token")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusAccepted, rr.Code)
}

func openAuthTestDB(t *testing.T) *sqlitestore.Store {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// selfAuthenticatedRoutesForTest builds the bypass matcher the daemon
// generates at startup, so middleware-level tests exercise the real route set.
func selfAuthenticatedRoutesForTest(t *testing.T) selfAuthenticatedRouteMatcher {
	t.Helper()
	srv := NewServer(ServerConfig{})
	t.Cleanup(func() { _ = srv.Close() })
	return newSelfAuthenticatedRouteMatcher(selfAuthenticatedRoutes(srv.API().OpenAPI()))
}
