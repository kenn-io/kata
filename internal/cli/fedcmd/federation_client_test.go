package fedcmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/client"
)

func TestLocalProfileCompatibilityClientsKeepResolvedCredential(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AUTH_TOKEN", "personal-token")
	t.Setenv("KATA_SERVER", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer work-token", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	resolved := client.ResolvedDaemon{BaseURL: server.URL, Token: "work-token", LocalProfile: &client.LocalProfileIdentity{Home: t.TempDir()}}
	ctx := context.WithValue(t.Context(), cli.ResolvedDaemonContextKey{}, resolved)
	for _, build := range []func(context.Context, string) (*http.Client, error){cli.HTTPClientFor, cli.LongRunningClientFor, cli.StreamingClientFor, federationSpokeHTTPClient} {
		hc, err := build(ctx, server.URL)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/projects", nil)
		require.NoError(t, err)
		resp, err := hc.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
}

func TestFederationSpokeAuthIgnoresInvalidServerConfig(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%v", named), func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			clitest.ResetFlags(t)
			t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_AUTH_TOKEN", "unrelated-local-token")
			t.Chdir(t.TempDir())
			spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/ping" {
					_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
					return
				}
				assert.Equal(t, "Bearer spoke-token", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(spoke.Close)
			data := fmt.Sprintf("active_daemon = \"spoke\"\n[[daemon]]\nname = \"spoke\"\nurl = %q\ntoken = \"spoke-token\"\n", spoke.URL) + clitest.UntrustedWebConfig
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(data), 0600))
			if named {
				cli.Flags.Daemon = "spoke"
			}
			hc, err := federationSpokeHTTPClient(t.Context(), spoke.URL)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, spoke.URL+"/probe", nil)
			require.NoError(t, err)
			response, err := hc.Do(req)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			assert.Equal(t, http.StatusNoContent, response.StatusCode)
		})
	}
}
