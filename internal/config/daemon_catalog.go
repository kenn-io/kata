package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
)

// TokenEnvError reports a catalog entry whose token_env variable is unset or
// empty.
type TokenEnvError struct {
	Daemon string
	Env    string
}

func (e *TokenEnvError) Error() string {
	return fmt.Sprintf("daemon %q: token_env %q is unset or empty", e.Daemon, e.Env)
}

// ClientToken resolves static credentials in token > token_file > token_env
// order. The transport resolves provider credentials when sending requests.
// A failed selected source never falls back to another credential.
// An unset or empty selected token_env retains the *TokenEnvError contract.
func (d CatalogDaemonConfig) ClientToken() (string, error) {
	token, source, err := ResolveSecret(d.Token, d.TokenFile, d.TokenEnv)
	if err != nil {
		if strings.HasPrefix(source, "env:") {
			return "", &TokenEnvError{Daemon: d.Name, Env: strings.TrimSpace(d.TokenEnv)}
		}
		return "", fmt.Errorf("daemon %q: %w", d.Name, err)
	}
	return token, nil
}

// HasClientToken reports a configured token selector without reading any
// credential file or environment variable.
func (d CatalogDaemonConfig) HasClientToken() bool {
	return d.TokenKind() != TokenKindNone
}

// Token source kinds reported by TokenKind.
const (
	TokenKindToken     = "token"
	TokenKindTokenFile = "token_file"
	TokenKindTokenEnv  = "token_env"
	TokenKindProvider  = "credential_provider" // #nosec G101 -- configuration field name.
	TokenKindNone      = "none"
)

// TokenKind names the credential selector with the precedence ClientToken
// uses (token > token_file > token_env), without reading any file or
// variable. Blank selectors are empty because the catalog reader trims them.
func (d CatalogDaemonConfig) TokenKind() string {
	switch {
	case d.CredentialProvider != nil:
		return TokenKindProvider
	case d.Token != "":
		return TokenKindToken
	case d.TokenFile != "":
		return TokenKindTokenFile
	case d.TokenEnv != "":
		return TokenKindTokenEnv
	default:
		return TokenKindNone
	}
}

// unixEndpoint returns the entry's URL when it names an absolute unix://
// socket path, and whether the URL uses the unix:// scheme at all.
func (d CatalogDaemonConfig) unixEndpoint() (endpoint string, isUnix bool) {
	socket, isUnix := strings.CutPrefix(d.URL, "unix://")
	if !isUnix || !filepath.IsAbs(socket) {
		return "", isUnix
	}
	return d.URL, true
}

// CredentialFreeURL returns the entry's endpoint without secrets: an HTTP(S)
// origin canonicalised as `kata daemon locate` prints it (userinfo, path, query
// and fragment dropped, default port omitted), or an absolute unix:// socket
// path as configured. Local entries, relative socket paths and unparsable URLs
// return "".
func (d CatalogDaemonConfig) CredentialFreeURL() string {
	if endpoint, isUnix := d.unixEndpoint(); isUnix {
		return endpoint
	}
	u, err := url.Parse(d.URL)
	if err != nil {
		return ""
	}
	origin, err := httpurl.CanonicalHTTPOrigin((&url.URL{Scheme: u.Scheme, Host: u.Host}).String())
	if err != nil {
		return ""
	}
	return origin
}

// DisplayEndpoint names where the entry points: "local", an absolute Unix
// socket endpoint, or an HTTP(S) host and port. It never includes HTTP URL
// userinfo.
func (d CatalogDaemonConfig) DisplayEndpoint() string {
	if d.Local {
		return "local"
	}
	if endpoint, isUnix := d.unixEndpoint(); isUnix {
		return endpoint
	}
	u, err := url.Parse(d.URL)
	if err != nil {
		return ""
	}
	return u.Host
}

// CatalogDaemon returns a copy of the named daemon catalog entry.
func (c *DaemonConfig) CatalogDaemon(name string) (CatalogDaemonConfig, bool) {
	for _, daemon := range c.Daemons {
		if daemon.Name == name {
			return daemon, true
		}
	}
	return CatalogDaemonConfig{}, false
}

// WebSyncHubs names mapped hubs without browsing credentials.
func (c *DaemonConfig) WebSyncHubs() []string {
	var hubs []string
	for _, project := range c.Federation.Projects {
		daemon, ok := c.CatalogDaemon(project.Hub)
		if ok && !daemon.HasClientToken() {
			hubs = append(hubs, daemon.Name)
		}
	}
	return hubs
}

// ActiveCatalogDaemon returns the entry active_daemon names.
func (c *DaemonConfig) ActiveCatalogDaemon() (CatalogDaemonConfig, bool) {
	if c.ActiveDaemon == "" {
		return CatalogDaemonConfig{}, false
	}
	return c.CatalogDaemon(c.ActiveDaemon)
}

// LocalFallbackDaemon is the entry a daemon switcher adds for the default local
// daemon when the catalog has none. Its name collides with no catalog entry.
func LocalFallbackDaemon(catalog []CatalogDaemonConfig) CatalogDaemonConfig {
	name := "local"
	for slices.ContainsFunc(catalog, func(d CatalogDaemonConfig) bool { return d.Name == name }) {
		name += "-local"
	}
	return CatalogDaemonConfig{Name: name, Local: true}
}
