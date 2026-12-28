package daemon_test

import (
	"net/http"
	"os"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/web"
)

func TestFaviconUsesWebDistributionWithOrWithoutMCP(t *testing.T) {
	ico, err := os.ReadFile("../../assets/icons/favicon.ico")
	require.NoError(t, err)
	ui, err := web.NewHandler(fstest.MapFS{
		"index.html":  {Data: []byte("<html></html>")},
		"favicon.ico": {Data: ico},
	})
	require.NoError(t, err)
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "without-mcp", true: "with-mcp"}[enabled], func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("test-token"), func(cfg *httpd.Config) {
				cfg.WebHandler = ui
				if enabled {
					cfg.MCPHandler = http.NotFoundHandler()
				}
			})
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				response, body := daemontest.EnvDoRaw(t, env, method, "/favicon.ico", nil, nil)
				require.Equal(t, http.StatusOK, response.StatusCode)
				require.Equal(t, "image/x-icon", response.Header.Get("Content-Type"))
				require.Equal(t, "no-cache", response.Header.Get("Cache-Control"))
				require.Equal(t, "nosniff", response.Header.Get("X-Content-Type-Options"))
				if method == http.MethodGet {
					require.Equal(t, ico, body)
				} else {
					require.Empty(t, body)
				}
			}
			response, _ := daemontest.EnvDoRaw(t, env, http.MethodGet, "/missing.ico", nil, nil)
			require.Equal(t, http.StatusNotFound, response.StatusCode)
		})
	}
	t.Run("mcp-without-ui", func(t *testing.T) {
		env := testenv.New(t, func(cfg *httpd.Config) { cfg.MCPHandler = http.NotFoundHandler() })
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			response, body := daemontest.EnvDoRaw(t, env, method, "/favicon.ico", nil, nil)
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Equal(t, "image/x-icon", response.Header.Get("Content-Type"))
			require.Equal(t, "public, max-age=86400", response.Header.Get("Cache-Control"))
			require.Equal(t, "nosniff", response.Header.Get("X-Content-Type-Options"))
			if method == http.MethodGet {
				require.Equal(t, ico, body)
			} else {
				require.Empty(t, body)
			}
		}
		response, body := daemontest.EnvDoRaw(t, env, http.MethodGet, "/icon.png", nil, nil)
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.Equal(t, "image/png", response.Header.Get("Content-Type"))
		require.NotEmpty(t, body)
	})
	t.Run("api-only", func(t *testing.T) {
		env := testenv.New(t)
		for _, path := range []string{"/favicon.ico", "/icon.png"} {
			response, _ := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, nil)
			require.Equal(t, http.StatusNotFound, response.StatusCode)
		}
	})
}
