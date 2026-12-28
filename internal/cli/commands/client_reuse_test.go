package commands

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestHTTPClientFor_ReusesConnectionPoolAndIsolatesMutations(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_HOME", t.TempDir())

	// Use a Unix socket endpoint because each uncached HTTPClientForResolved
	// call creates an isolated *http.Transport (unlike plain TCP, which shares
	// http.DefaultTransport). Removing the context client cache will therefore
	// open a separate connection per client and fail the connection-count check.
	dir, err := os.MkdirTemp("", "kata-cli-reuse-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "api.sock")

	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", sockPath)
	require.NoError(t, err)

	var newConns atomic.Int64
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		},
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("KATA_SERVER", "unix://"+sockPath)
	api, err := cli.DialDaemon(t.Context())
	require.NoError(t, err)
	require.Equal(t, sockPath, api.Resolved.UnixSocket)

	c1, err := cli.HTTPClientFor(api.Ctx, api.BaseURL)
	require.NoError(t, err)
	c2, err := cli.HTTPClientFor(api.Ctx, api.BaseURL)
	require.NoError(t, err)

	assert.NotSame(t, api.Client, c1, "httpClientFor must return a shallow copy to isolate per-caller mutations")
	assert.NotSame(t, c1, c2, "httpClientFor must return a shallow copy to isolate per-caller mutations")

	for _, hc := range []*http.Client{api.Client, c1, c2} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.BaseURL+"/ping", nil)
		require.NoError(t, err)
		resp, err := hc.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
	}
	assert.Equal(t, int64(1), newConns.Load(), "initial daemon client and subsequent httpClientFor calls should reuse one keep-alive connection")

	// Mutating c1 must not affect subsequent callers.
	c1.Timeout = 42 * time.Second
	c1.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c3, err := cli.HTTPClientFor(api.Ctx, api.BaseURL)
	require.NoError(t, err)
	assert.Equal(t, api.Client.Timeout, c3.Timeout)
	assert.NotEqual(t, c1.Timeout, c3.Timeout)

	// A different base URL must not reuse the cached Unix-socket daemon client.
	var otherHits atomic.Int64
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(otherSrv.Close)
	other, err := cli.HTTPClientFor(api.Ctx, otherSrv.URL)
	require.NoError(t, err)
	otherReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, otherSrv.URL+"/ping", nil)
	require.NoError(t, err)
	otherResp, err := other.Do(otherReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, otherResp.Body)
	require.NoError(t, otherResp.Body.Close())
	assert.Equal(t, int64(1), otherHits.Load(), "other base URL must route to its own endpoint, not the cached Unix socket")
	assert.Equal(t, int64(1), newConns.Load())
}
