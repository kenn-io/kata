package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/client"
)

func TestHTTPClientFor_ReusesConnectionPoolAndIsolatesMutations(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	ctx := context.WithValue(t.Context(), client.BaseURLKey{}, srv.URL)
	api, err := dialDaemon(ctx)
	require.NoError(t, err)

	c1, err := httpClientFor(api.ctx, api.baseURL)
	require.NoError(t, err)
	c2, err := httpClientFor(api.ctx, api.baseURL)
	require.NoError(t, err)

	assert.NotSame(t, c1, c2, "httpClientFor must return a shallow copy to isolate per-caller mutations")

	for _, hc := range []*http.Client{c1, c2} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/ping", nil)
		require.NoError(t, err)
		resp, err := hc.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
	}
	assert.Equal(t, int64(1), newConns.Load(), "sequential calls via httpClientFor should reuse one keep-alive connection")

	// Mutating c1 must not affect subsequent callers.
	c1.Timeout = 42 * time.Second
	c1.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c3, err := httpClientFor(api.ctx, api.baseURL)
	require.NoError(t, err)
	assert.Equal(t, api.client.Timeout, c3.Timeout)
	assert.NotEqual(t, c1.Timeout, c3.Timeout)

	// A different base URL must not reuse the cached daemon client's connection pool.
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(otherSrv.Close)
	other, err := httpClientFor(api.ctx, otherSrv.URL)
	require.NoError(t, err)
	assert.NotEqual(t, api.client.Transport, other.Transport)
}
