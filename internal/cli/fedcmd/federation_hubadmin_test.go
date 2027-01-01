package fedcmd

import (
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
)

type hubBusyThenSuccess struct{ calls int }

func (tr *hubBusyThenSuccess) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.calls++
	if tr.calls == 1 {
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"5"}}, Body: io.NopCloser(strings.NewReader("Rate exceeded.")), Request: req}, nil
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
}

func TestHubAdminClientRetriesFiveSecondHint(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	synctest.Test(t, func(t *testing.T) {
		hc, err := hubAdminClient(t.Context(), hubAdminAuth{url: "https://hub.example"})
		require.NoError(t, err)
		transport := &hubBusyThenSuccess{}
		busy := hc.Transport.(cli.BusyTransport)
		busy.Next = transport
		hc.Transport = busy
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://hub.example", strings.NewReader("payload"))
		require.NoError(t, err)
		resp, err := hc.Do(req) //nolint:gosec // fake transport
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, 2, transport.calls)
	})
}

// catalog builds a minimal daemon catalog for resolver tests.
func catalog(entries ...config.CatalogDaemonConfig) *config.DaemonConfig {
	return &config.DaemonConfig{Daemons: entries}
}

// TestResolveHubAdminAuthExplicitTokenKeepsBindingURL asserts an explicit
// --hub-token-env wins and the target URL stays the binding's hub URL.
func TestResolveHubAdminAuthExplicitTokenKeepsBindingURL(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "explicit")
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://other.example", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub", hubTokenEnv: "EXAMPLE_HUB_TOKEN"}) //nolint:gosec // G101: environment variable name, not a credential.
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.url != "https://bound.example" {
		t.Fatalf("url should be the binding hub URL, got %q", out.url)
	}
	if out.token != "explicit" {
		t.Fatalf("token should be the explicit --hub-token-env, got %q", out.token)
	}
}

func TestResolveHubAdminAuthEmptyExplicitEnvDoesNotFallBack(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "")
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://hub.example", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://hub.example", hubTokenEnv: "EXAMPLE_HUB_TOKEN"}) //nolint:gosec // G101: environment variable name, not a credential.
	require.ErrorIs(t, err, config.ErrCredentialSource)
	require.Empty(t, out.token)
}

// TestResolveHubAdminAuthNamedEntryURLMismatchErrors: a --hub <name> entry
// whose URL differs from the binding's hub URL must be rejected. Attaching its
// token while targeting the binding URL would send that entry's admin token to
// a foreign origin (the binding hub); deliberate cross-origin token use is
// --hub-token-env only.
func TestResolveHubAdminAuthNamedEntryURLMismatchErrors(t *testing.T) {
	_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://trusted.example", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub"})
	if err == nil {
		t.Fatalf("expected an error when the named entry's URL does not match the binding hub URL")
	}
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
}

// TestResolveHubAdminAuthNamedEntryMatchingURLUsesToken: a --hub <name> entry
// whose URL matches the binding hub URL (modulo trailing slash) supplies its
// token, and the target stays the normalized binding URL.
func TestResolveHubAdminAuthNamedEntryMatchingURLUsesToken(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://bound.example/", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.url != "https://bound.example" {
		t.Fatalf("url must stay the binding hub URL, got %q", out.url)
	}
	if out.token != "catalog-token" {
		t.Fatalf("token should come from the catalog entry, got %q", out.token)
	}
}

func TestResolveHubAdminAuthNamedEntryMatchesCanonicalOriginAndKeepsBindingPath(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "HTTPS://BOUND.EXAMPLE:443", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example/reverse-proxy", hubName: "hub"})

	require.NoError(t, err)
	assert.Equal(t, "catalog-token", out.token)
	assert.Equal(t, "https://bound.example/reverse-proxy", out.url)
}

// TestResolveHubAdminAuthNamedEntryNotFoundErrors: an explicitly selected
// --hub <name> that resolves to no catalog entry must error rather than
// silently falling through to URL-match or the unauthenticated fallback.
func TestResolveHubAdminAuthNamedEntryNotFoundErrors(t *testing.T) {
	_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://bound.example", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "other-hub"})
	if err == nil {
		t.Fatalf("expected an error when --hub names a missing catalog entry")
	}
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
}

// TestResolveHubAdminAuthURLMatchToleratesTrailingSlash asserts the catalog
// URL match normalizes trailing slashes on both sides (#273).
func TestResolveHubAdminAuthURLMatchToleratesTrailingSlash(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://bound.example/", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "https://bound.example"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.token != "catalog-token" {
		t.Fatalf("trailing-slash URL should still match, got token %q", out.token)
	}
	if out.url != "https://bound.example" {
		t.Fatalf("url should be the normalized binding URL, got %q", out.url)
	}
}

func TestResolveHubAdminAuthAutomaticallyMatchesCanonicalOriginAndKeepsBindingPath(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "HTTP://BOUND.EXAMPLE:80", Token: "catalog-token",
	}), hubAuthInputs{hubURL: "http://bound.example/reverse-proxy"})

	require.NoError(t, err)
	assert.Equal(t, "catalog-token", out.token)
	assert.Equal(t, "http://bound.example/reverse-proxy", out.url)
}

func TestResolveHubAdminAuthPrefersExactPathWithinSharedOrigin(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(
		config.CatalogDaemonConfig{
			Name: "hub-a", URL: "https://bound.example/hub-a", Token: "token-a",
		},
		config.CatalogDaemonConfig{
			Name: "hub-b", URL: "HTTPS://BOUND.EXAMPLE:443/hub-b/", Token: "token-b",
		},
	), hubAuthInputs{hubURL: "https://bound.example/hub-b"})

	require.NoError(t, err)
	assert.Equal(t, "token-b", out.token)
	assert.Equal(t, "https://bound.example/hub-b", out.url)
}

func TestResolveHubAdminAuthRejectsAmbiguousSharedOrigin(t *testing.T) {
	_, err := resolveHubAdminAuth(catalog(
		config.CatalogDaemonConfig{
			Name: "hub-a", URL: "https://bound.example/hub-a", Token: "token-a",
		},
		config.CatalogDaemonConfig{
			Name: "hub-b", URL: "https://bound.example/hub-b", Token: "token-b",
		},
	), hubAuthInputs{hubURL: "https://bound.example/other"})

	cliErr := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, "hub_catalog_origin_ambiguous", cliErr.Code)
}

func TestResolveHubAdminAuthCanonicalOriginErrors(t *testing.T) {
	t.Run("named catalog URL", func(t *testing.T) {
		_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
			Name: "hub", URL: "https://bound.example:not-a-port", Token: "catalog-token",
		}), hubAuthInputs{
			hubURL:  "https://bound.example:not-a-port",
			hubName: "hub",
		})

		require.Error(t, err)
	})

	t.Run("automatic binding URL", func(t *testing.T) {
		_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
			Name: "hub", URL: "https://bound.example", Token: "catalog-token",
		}), hubAuthInputs{hubURL: "https://bound.example:not-a-port/reverse-proxy"})

		require.Error(t, err)
	})
}

// TestResolveHubAdminAuthUsesBindingAllowInsecure asserts allow_insecure for
// the hub client comes from the binding, not the catalog entry.
func TestResolveHubAdminAuthUsesBindingAllowInsecure(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
		Name: "hub", URL: "https://bound.example", Token: "catalog-token", AllowInsecure: false,
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub", allowInsecure: true})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !out.allowInsecure {
		t.Fatalf("allowInsecure should come from the binding (true), got %v", out.allowInsecure)
	}
}

// TestResolveHubAdminAuthUnionsSameOriginCatalogAllowInsecure: a catalog entry
// for the SAME origin carries the operator's own transport opt-in, so it can
// restore allow_insecure when the binding-side flag was lost with the
// credential (partial-leave recovery). Opt-ins union; a catalog entry can add
// the opt-in for its origin but never remove the binding's.
func TestResolveHubAdminAuthUnionsSameOriginCatalogAllowInsecure(t *testing.T) {
	t.Run("named entry", func(t *testing.T) {
		out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
			Name: "hub", URL: "http://hub.internal:7373", Token: "catalog-token", AllowInsecure: true,
		}), hubAuthInputs{hubURL: "http://hub.internal:7373", hubName: "hub"})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if !out.allowInsecure {
			t.Fatalf("same-origin named entry allow_insecure should union in, got %v", out.allowInsecure)
		}
	})

	t.Run("url-matched entry", func(t *testing.T) {
		out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{
			Name: "hub", URL: "http://hub.internal:7373", Token: "catalog-token", AllowInsecure: true,
		}), hubAuthInputs{hubURL: "http://hub.internal:7373"})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if !out.allowInsecure {
			t.Fatalf("same-origin URL-matched entry allow_insecure should union in, got %v", out.allowInsecure)
		}
	})
}

// TestResolveHubAdminAuthNoEntryGlobalFallback asserts the no-entry case yields
// an empty token (the caller then falls back to global auth) with no error.
func TestResolveHubAdminAuthNoEntryGlobalFallback(t *testing.T) {
	out, err := resolveHubAdminAuth(catalog(), hubAuthInputs{hubURL: "https://bound.example"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.token != "" {
		t.Fatalf("no matching entry should yield empty token, got %q", out.token)
	}
	if out.url != "https://bound.example" {
		t.Fatalf("url should be the binding URL, got %q", out.url)
	}
}

// TestResolveHubAdminAuthSelectedTokenEnvUnsetErrors is Fix 2: when a SELECTED
// catalog entry (by name) has token_env set but the env var is empty, resolving
// must error rather than silently fall back to global daemon auth.
func TestResolveHubAdminAuthSelectedTokenEnvUnsetErrors(t *testing.T) {
	t.Setenv("KATA_TEST_MISSING_HUB_TOKEN", "")
	_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{ //nolint:gosec // G101 false positive: token_env holds an env var NAME, not a credential
		Name: "hub", URL: "https://bound.example", TokenEnv: "KATA_TEST_MISSING_HUB_TOKEN",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub"})
	if err == nil {
		t.Fatalf("expected an error when selected entry's token_env is unset")
	}
}

// TestResolveHubAdminAuthURLMatchTokenEnvUnsetErrors is Fix 2 for the URL-match
// selection branch: a URL-matched entry with an empty token_env also errors.
func TestResolveHubAdminAuthURLMatchTokenEnvUnsetErrors(t *testing.T) {
	t.Setenv("KATA_TEST_MISSING_HUB_TOKEN", "")
	_, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{ //nolint:gosec // G101 false positive: token_env holds an env var NAME, not a credential
		Name: "hub", URL: "https://bound.example", TokenEnv: "KATA_TEST_MISSING_HUB_TOKEN",
	}), hubAuthInputs{hubURL: "https://bound.example"})
	if err == nil {
		t.Fatalf("expected an error when URL-matched entry's token_env is unset")
	}
}

// TestResolveHubAdminAuthSelectedTokenEnvSetSucceeds confirms a populated
// token_env on a selected entry resolves to that token.
func TestResolveHubAdminAuthSelectedTokenEnvSetSucceeds(t *testing.T) {
	t.Setenv("KATA_TEST_HUB_TOKEN", "env-token")
	out, err := resolveHubAdminAuth(catalog(config.CatalogDaemonConfig{ //nolint:gosec // G101 false positive: token_env holds an env var NAME, not a credential
		Name: "hub", URL: "https://bound.example", TokenEnv: "KATA_TEST_HUB_TOKEN",
	}), hubAuthInputs{hubURL: "https://bound.example", hubName: "hub"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.token != "env-token" {
		t.Fatalf("token should come from token_env, got %q", out.token)
	}
}

// TestHubAdminClientNeverSendsGlobalTokenWithoutHubCredential: when no
// hub-specific credential resolves, the hub client must be unauthenticated —
// the local daemon's global bearer token must not leak to the hub origin.
func TestHubAdminClientNeverSendsGlobalTokenWithoutHubCredential(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "local-daemon-secret")
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hc, err := hubAdminClient(t.Context(), hubAdminAuth{url: srv.URL})
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/federation/enrollments", nil)
	require.NoError(t, reqErr)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Empty(t, got, "global daemon token must not be sent to the hub origin")
}

func TestHubAdminClientHonorsTrustPrivateNetwork(t *testing.T) {
	home := t.TempDir()
	localTokenFile := filepath.Join(home, "missing-local-token")
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", localTokenFile)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	configBody := fmt.Sprintf("[auth]\ntrust_private_network = true\ntoken_file = %q\n", localTokenFile)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(configBody), 0o600))

	hc, err := hubAdminClient(t.Context(), hubAdminAuth{
		url:   "http://100.64.0.5:7373",
		token: "hub-admin-token",
	})

	require.NoError(t, err)
	assert.NotNil(t, hc)
}

func TestResolveHubAdminAuthExplicitTokenWithSharedOrigin(t *testing.T) {
	t.Setenv("EXAMPLE_HUB_TOKEN", "explicit")
	cat := catalog(
		config.CatalogDaemonConfig{Name: "a", URL: "https://hub.example", TokenEnv: "UNSET_HUB_TOKEN", AllowInsecure: true}, //nolint:gosec // G101: synthetic environment-variable name, not a credential.
		config.CatalogDaemonConfig{Name: "b", URL: "https://hub.example", Token: "unused"},
	)
	t.Setenv("UNSET_HUB_TOKEN", "")
	for _, name := range []string{"a", "b", ""} {
		t.Run(name, func(t *testing.T) {
			out, err := resolveHubAdminAuth(cat, hubAuthInputs{hubURL: "https://hub.example", hubTokenEnv: "EXAMPLE_HUB_TOKEN", hubName: name}) //nolint:gosec // G101: environment variable name, not a credential.
			require.NoError(t, err)
			assert.Equal(t, "explicit", out.token)
			assert.Equal(t, name == "a", out.allowInsecure)
		})
	}
}

func TestHubAdminCatalogCertificateSurvivesExplicitToken(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer example-override", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	data := fmt.Sprintf("[[daemon]]\nname='team'\nurl=%q\ncertificate=%q\ncredential_provider=['unused-helper']\n", server.URL, cert)
	cfg, err := config.ParseDaemonCatalog("config.toml", []byte(data))
	require.NoError(t, err)
	const env = "EXAMPLE_HUB_AUTH"
	t.Setenv(env, "example-override")
	auth, err := resolveHubAdminAuth(cfg, hubAuthInputs{hubName: "team", hubURL: server.URL, hubTokenEnv: env})
	require.NoError(t, err)
	hc, err := hubAdminClient(t.Context(), auth)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}
