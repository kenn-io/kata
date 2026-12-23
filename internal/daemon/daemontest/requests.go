package daemontest

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// DoReq builds and executes an arbitrary-method HTTP request against ts. When
// body is non-nil it is JSON-encoded and Content-Type is set automatically;
// extra headers are layered on top. The response body is fully drained and
// returned, and resp.Body is closed before the function returns.
func DoReq(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		js, err := json.Marshal(body)
		require.NoError(t, err)
		bodyReader = bytes.NewReader(js)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, bodyReader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	bs, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, bs
}

// OutcomeTransport answers HTTP requests with a function.
type OutcomeTransport func(*http.Request) (*http.Response, error)

// RoundTrip calls the function.
func (rt OutcomeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }
