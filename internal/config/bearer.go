package config

import (
	"fmt"
	"net"
	"net/http"
	"net/url"

	"go.kenn.io/kata/internal/httpurl"
)

// ConfigureClient attaches an origin-pinned bearer transport to c under this
// policy.
//
// The target is validated whether or not a token is present (decision D2,
// daemon-strict). A safe target can use a pinned certificate independently
// of its credentials. An unsafe target is an error even without a token, so a
// misrouted or plaintext-exposed endpoint is reported at construction instead
// of silently producing a client that will fail later as an opaque 401. Legal
// deployments stay legal through TrustPrivateNetwork and
// AllowInsecurePlaintext.
func (p BearerPolicy) ConfigureClient(c *http.Client, baseURL, token string) error {
	if c == nil {
		return fmt.Errorf("nil HTTP client for bearer configuration")
	}
	origin, err := p.OriginForBaseURL(baseURL)
	if err != nil {
		return err
	}
	if err := p.pin(c); err != nil {
		return err
	}
	c.Transport = p.Transport(c.Transport, token, origin)
	return nil
}

// ConfigureBearerClient uses only the project grant for authorization.
// The grant retains the hub's TLS roots independently of catalog credentials.
func (credential FederationCredential) ConfigureBearerClient(client *http.Client, trustPrivateNetwork bool) error {
	p := BearerPolicy{AllowInsecurePlaintext: credential.AllowInsecure, TrustPrivateNetwork: trustPrivateNetwork}
	if credential.Certificate != "" {
		transport, err := CertificateTransport(credential.HubURL, credential.Certificate)
		if err != nil {
			return err
		}
		p.CatalogTransport = transport
	}
	return p.ConfigureClient(client, credential.HubURL, credential.Token)
}

// ResolvedBearerTrustPrivateNetwork reports the operator's configured
// private-network trust decision ([auth].trust_private_network, or
// KATA_TRUST_PRIVATE_NETWORK when the config cannot be read).
func ResolvedBearerTrustPrivateNetwork() bool {
	auth, err := ReadAuthConfigForPolicy()
	if err != nil {
		return EnvTruthy("KATA_TRUST_PRIVATE_NETWORK")
	}
	return auth.TrustPrivateNetwork
}

// BearerPolicy controls bearer-token target validation.
type BearerPolicy struct {
	CatalogTransport
	// TrustPrivateNetwork allows plaintext HTTP only for literal non-public
	// IPs. It is intended for daemon-wide private-network opt-in.
	TrustPrivateNetwork bool
	// AllowInsecurePlaintext skips the plaintext target safety check. Origin
	// pinning still applies, so cross-origin redirects cannot receive tokens.
	AllowInsecurePlaintext bool
}

// CheckTargetURL reports whether u is a safe target for a bearer token under
// this policy. It is the single definition of that rule: the per-request guard
// in bearerTransport.RoundTrip, construction-time validation in
// ConfigureClient, and OriginForBaseURL all go through here.
//
// AllowInsecurePlaintext skips the plaintext-exposure judgement but NOT the
// shape rules — an unparseable scheme or a missing host is still refused, and
// origin pinning (applied by the transport) still prevents a token following a
// cross-origin redirect. That combination is what makes an explicit
// allow_insecure target safe to pin a token to.
func (p BearerPolicy) CheckTargetURL(u *url.URL) error {
	if u == nil {
		return fmt.Errorf("nil URL for bearer-token safety check")
	}
	if u.Host == "kata.invalid" {
		return nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q for bearer-token client", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("bearer-token target %q must include host", u.Redacted())
	}
	if p.AllowInsecurePlaintext || u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if host == "" || host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	if p.TrustPrivateNetwork {
		ip := net.ParseIP(host)
		if ip == nil {
			return fmt.Errorf("plaintext trusted-private-network bearer target %q rejected: address %q is not a literal IP", u.Redacted(), host)
		}
		if ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnatBlock.Contains(ip) {
			return nil
		}
		return fmt.Errorf("plaintext trusted-private-network bearer target %q rejected: address %q is not non-public", u.Redacted(), host)
	}
	return fmt.Errorf("refusing to attach bearer token to plaintext non-loopback URL %q - "+
		"the daemon does not terminate TLS, so the token would travel in cleartext; "+
		"use a Unix socket or loopback address, tunnel via SSH, terminate TLS "+
		"in a reverse proxy, or opt into the private network with "+
		"KATA_TRUST_PRIVATE_NETWORK=1 ([auth].trust_private_network)", u.Redacted())
}

// OriginForBaseURL validates baseURL under this policy and returns the
// canonical scheme://host origin the bearer is pinned to.
func (p BearerPolicy) OriginForBaseURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse base URL %q for bearer-token safety check: %w", baseURL, err)
	}
	if err := p.CheckTargetURL(u); err != nil {
		return "", err
	}
	return httpurl.CanonicalHTTPOrigin(baseURL)
}

// Transport attaches the supplied token or acquires a provider lease per
// request. Without either credential it returns base unchanged. ConfigureClient
// validates the target and sets up TLS before wrapping the transport.
func (p BearerPolicy) Transport(base http.RoundTripper, token, origin string) http.RoundTripper {
	if token == "" && p.provider == nil {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &bearerTransport{base: base, token: token, origin: origin, policy: p}
}

type bearerTransport struct {
	base   http.RoundTripper
	token  string
	origin string
	policy BearerPolicy
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach base.
func (t *bearerTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" {
		return t.base.RoundTrip(req)
	}
	if err := t.policy.CheckTargetURL(req.URL); err != nil {
		return nil, err
	}
	reqOrigin, err := httpurl.CanonicalHTTPOrigin(req.URL.String())
	if err != nil {
		return nil, fmt.Errorf("canonicalize bearer request origin: %w", err)
	}
	boundOrigin, err := httpurl.CanonicalHTTPOrigin(t.origin)
	if err != nil {
		return nil, fmt.Errorf("canonicalize bound bearer origin: %w", err)
	}
	if reqOrigin != boundOrigin {
		return nil, fmt.Errorf("refusing to attach bearer token to %q - "+
			"client is bound to daemon origin %q; cross-origin redirects "+
			"are blocked to prevent token leakage", reqOrigin, boundOrigin)
	}
	token := t.token
	var lease *daemonLease
	if token == "" && t.policy.provider != nil {
		lease, err = t.policy.provider.acquire(req.Context())
		if err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		token = lease.token
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+token)
	response, err := t.base.RoundTrip(clone)
	if lease != nil && response != nil && response.StatusCode == http.StatusUnauthorized {
		t.policy.provider.invalidate(lease)
	}
	return response, err
}

// cgnatBlock is RFC6598 100.64.0.0/10. Go's net.IP.IsPrivate() intentionally
// excludes it, but private overlay networks commonly use this range.
var cgnatBlock = &net.IPNet{
	IP:   net.IPv4(100, 64, 0, 0),
	Mask: net.CIDRMask(10, 32),
}
