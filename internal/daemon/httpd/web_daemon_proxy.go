package httpd

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	// WebDaemonProxyPrefix is the route prefix for requests the web UI sends to
	// another daemon.
	WebDaemonProxyPrefix = "/api/v1/ui/proxy"
)

// WebDaemonProxyRequestAllowed reports whether the web UI may send this
// request to another daemon.
func WebDaemonProxyRequestAllowed(r *http.Request, path string) bool {
	if path == "/api/v1/daemon/settings" {
		return false
	}
	if path == "/api/v1/embeddings/local/restart" {
		return false
	}
	if path == "/api/v1/embeddings/local" {
		return r.Method == http.MethodGet
	}
	// Project sync status is a source-origin read. Target credentials must not
	// expose federation topology or GitHub sync through the ordinary SPA gateway.
	if strings.Contains(path, "/federation/") || strings.HasSuffix(path, "/issue-sync/github/status") {
		return false
	}
	if strings.HasPrefix(path, WebDaemonProxyPrefix) {
		return false
	}
	// The roster and browser telemetry belong to the daemon serving the page.
	if path == "/api/v1/ui/daemons" || path == "/api/v1/ui/telemetry" || path == "/api/v1/ui/github-import" || path == "/api/v1/ui/folders" {
		return false
	}
	if (path == pathPing || path == pathHealth) && r.Method == http.MethodGet {
		return true
	}
	if path == "/api/v1/projects/resolve" && r.Method == http.MethodPost {
		return true
	}
	request := &http.Request{Method: r.Method, URL: &url.URL{Path: path, RawQuery: r.URL.RawQuery}}
	return webLocalSPARequestAllowed(request)
}
