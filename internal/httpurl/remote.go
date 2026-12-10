package httpurl

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// remoteDialTimeout bounds one connection attempt to a remote hub or daemon
// across every address its name resolves to. net/http detaches dials from the
// request deadline, so this is the only limit on a dial to an address that
// never answers. net.Dialer splits it across the addresses (at least 2 s
// each), so a name with two addresses gives each about 3 s.
const remoteDialTimeout = 6 * time.Second

// remoteMinRequestTimeout lets a request outlast one dial that spends its
// whole budget moving past a silent address.
const remoteMinRequestTimeout = remoteDialTimeout + 5*time.Second

// RemoteTransport is shared by every client of a non-loopback target so they
// share one connection pool. HTTP/2 pings close a connection whose peer went
// silent instead of leaving requests queued on it. Tests that route fake hub
// hostnames replace it, as they replace http.DefaultTransport.
var RemoteTransport http.RoundTripper = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: remoteDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	HTTP2:                 &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second},
	MaxIdleConns:          100,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: time.Second,
}

// TransportFor returns the transport for requests to baseURL: RemoteTransport
// for any host other than this machine, and http.DefaultTransport for
// loopback targets.
func TransportFor(baseURL string) http.RoundTripper {
	if isRemoteBaseURL(baseURL) {
		return RemoteTransport
	}
	return http.DefaultTransport
}

// TimeoutFor returns the request budget for baseURL. Loopback targets and a
// zero (unlimited) budget keep d; remote targets get at least one full dial
// plus 5 s, since a shorter budget can never reach a second address.
func TimeoutFor(baseURL string, d time.Duration) time.Duration {
	if d == 0 || !isRemoteBaseURL(baseURL) {
		return d
	}
	return max(d, remoteMinRequestTimeout)
}

// isRemoteBaseURL reports whether baseURL names another host. An empty host
// (an unresolved or Unix-socket target) is local.
func isRemoteBaseURL(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return true
	}
	host := u.Hostname()
	if host == "" || strings.EqualFold(host, "localhost") || strings.EqualFold(host, "kata.invalid") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}
