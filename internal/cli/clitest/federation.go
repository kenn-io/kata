package clitest

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// FastFailCLIHubURL returns the address of a hub that refuses every request at
// once.
func FastFailCLIHubURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// CLIViolationSpokeUID is the spoke instance that IngestCLIClaimViolation
// reports.
const CLIViolationSpokeUID = "01HZNQ7VFPK1XGD8R5MABCD4FF"
