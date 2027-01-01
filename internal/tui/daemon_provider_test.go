package tui

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonProviderAPIAndStream(t *testing.T) {
	if os.Getenv("KATA_TEST_TUI_PROVIDER") != "" {
		f, err := os.OpenFile("invoked", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(1)
		}
		_ = f.Close()
		fmt.Print(`{"version":1,"token":"example-access"}`)
		os.Exit(0)
	}
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Chdir(home)
	t.Setenv("KATA_TEST_TUI_PROVIDER", "1")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/ping" {
			assert.Empty(t, r.Header.Get("Authorization"))
			_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"example"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer example-access" {
			w.WriteHeader(401)
			return
		}
		_, _ = fmt.Fprint(w, `{"reset_required":true,"next_after_id":42}`)
	}))
	t.Cleanup(server.Close)
	exe, err := os.Executable()
	require.NoError(t, err)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	data := fmt.Sprintf("[[daemon]]\nname='team'\nurl=%q\ncertificate=%q\ncredential_provider=[%q,'-test.run=^TestDaemonProviderAPIAndStream$']\n", server.URL, cert, exe)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(data), 0o600))
	conn, err := bootDaemonConnection(t.Context(), Options{DaemonName: "team", ProjectName: "example"})
	require.NoError(t, err)
	assert.Equal(t, int64(42), conn.init.eventID)
	assert.Equal(t, "token", daemonAuth(conn.catalog[0]))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/events/stream", nil)
	require.NoError(t, err)
	resp, err := conn.sseHC.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 200, resp.StatusCode)
}
