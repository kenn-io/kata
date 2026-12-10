// Package remotehttp holds the HTTP transport and request budgets shared by
// every client of a remote kata hub or daemon.
package remotehttp

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RemoteDialTimeout bounds one connection attempt to a remote hub or daemon
// across every address its name resolves to. net/http detaches dials from the
// request deadline, so this is the only limit on a dial to an address that
// never answers. net.Dialer splits it across the addresses (at least 2 s
// each), so a name with two addresses gives each about 3 s.
const RemoteDialTimeout = 6 * time.Second

// remoteMinRequestTimeout lets a request outlast one dial that spends its
// whole budget moving past a silent address.
const remoteMinRequestTimeout = RemoteDialTimeout + 5*time.Second

// Transport is shared by every client of a non-loopback target so they share
// one connection pool. HTTP/2 pings close a connection whose peer went silent
// instead of leaving requests queued on it. Like http.DefaultTransport, a
// process may replace it to route all of its remote traffic elsewhere.
var Transport http.RoundTripper = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: RemoteDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	HTTP2:                 &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second},
	MaxIdleConns:          100,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: time.Second,
}

// TransportFor returns the transport for requests to baseURL: the shared
// remote transport for any host other than this machine, and
// http.DefaultTransport for loopback targets.
func TransportFor(baseURL string) http.RoundTripper {
	if isRemoteBaseURL(baseURL) {
		return Transport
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

func isRemoteBaseURL(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return true
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}
