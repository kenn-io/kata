package realdaemon

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// UnixConsumerEndpoint exposes the real authenticated daemon and SQLite store
// through an independent Unix endpoint, without publishing a runtime record for that endpoint.
func UnixConsumerEndpoint(t *testing.T, target string, observers ...func(*http.Request)) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "kata-cli-uds-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	listener, err := new(net.ListenConfig).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	upstream, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, observe := range observers {
			observe(r)
		}
		proxy.ServeHTTP(w, r)
	}), ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	stop := func() { _ = server.Close() }
	t.Cleanup(stop)
	return path, stop
}
