package issuecmd

import (
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestDaemonTransportPropagatesRequestTimeoutHeader(t *testing.T) {
	var seenHeader atomic.Value
	srv := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader.Store(r.Header.Get(api.RequestTimeoutHeader))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("KATA_HTTP_TIMEOUT", "12s")
	hc, err := cli.MarkDaemonHTTPClient(srv.URL, &http.Client{Timeout: cli.EnvHTTPTimeout(cli.DefaultHTTPTimeout)})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/v1/ping", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	raw, _ := seenHeader.Load().(string)
	ms, err := strconv.ParseInt(raw, 10, 64)
	require.NoError(t, err, "header %q", raw)
	assert.Greater(t, ms, int64(10_000))
	assert.LessOrEqual(t, ms, int64(12_000))
}
