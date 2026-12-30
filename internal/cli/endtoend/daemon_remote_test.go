package endtoend

import (
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestRemoteCredentialHelper(_ *testing.T) {
	if os.Getenv("KATA_TEST_REMOTE_HELPER") == "" {
		return
	}
	if os.Args[len(os.Args)-1] != "literal $arg" {
		os.Exit(1)
	}
	fmt.Print(`{"version":1,"token":"example-bearer"}`)
	os.Exit(0)
}

func TestRemoteDaemonCLIAndMCP(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_TEST_REMOTE_HELPER", "1")
	t.Chdir(t.TempDir())
	var health, pings, projects atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			pings.Add(1)
			assert.Empty(t, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer example-bearer" {
			http.Error(w, "missing credentials", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v1/projects" {
			projects.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"projects":[{"id":42,"uid":"01HAAAAAAAAAAAAAAAAAAAAAAA","name":"example-project","metadata":{},"revision":1,"created_at":"2026-08-11T00:00:00Z"}]}`)
			return
		}
		if realdaemon.ServeMCPTestHealth(w, r) {
			health.Add(1)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	exe, err := os.Executable()
	require.NoError(t, err)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	doc, err := json.Marshal(map[string]any{
		"version": 1, "name": "team", "url": server.URL, "activate": true, "certificate": string(cert),
		"credential_provider": []string{exe, "-test.run=^TestRemoteCredentialHelper$", "--", "literal $arg"},
	})
	require.NoError(t, err)
	out, stderr, err := clitest.ExecuteRootCaptureWithInput(t.Context(), t, string(doc), "daemon", "remote", "configure", "--json")
	require.NoError(t, err, stderr)
	assert.NotContains(t, out, "literal $arg")
	assert.NotContains(t, out, "BEGIN CERTIFICATE")
	out, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), "daemon", "locate", "--json")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, server.URL)
	require.Positive(t, pings.Load())
	out, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), "--daemon", "team", "health", "--json")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, server.URL)
	require.Equal(t, int32(1), health.Load())
	_, stderr, err = clitest.ExecuteRootCaptureWithInput(t.Context(), t, "", "mcp", "serve", "--projects", "example-project")
	require.NoError(t, err, stderr)
	require.Equal(t, int32(2), health.Load())
	require.Equal(t, int32(1), projects.Load())
	data, _, err := cli.ReadDaemonConfig(filepath.Join(home, "config.toml"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example-bearer")
}
