package client

import "go.kenn.io/kata/internal/config"

// TokenSource names which credential selector a catalog entry sets.
type TokenSource string

// TokenSource values, in the precedence a connection resolves them.
const (
	TokenSourceToken     TokenSource = config.TokenKindToken
	TokenSourceTokenFile TokenSource = config.TokenKindTokenFile
	TokenSourceTokenEnv  TokenSource = config.TokenKindTokenEnv
	TokenSourceProvider  TokenSource = config.TokenKindProvider
	TokenSourceNone      TokenSource = config.TokenKindNone
)

// CatalogDaemon is one [[daemon]] entry in <KATA_HOME>/config.toml. It carries
// no credentials.
type CatalogDaemon struct {
	Name string
	// Local is true for a local entry, including a pinned local profile.
	Local bool
	// Endpoint is "local" for a local entry and the URL's host[:port] for a
	// remote one. It is for display; DiscoverOptions.Daemon connects by Name.
	Endpoint string
	// URL is, for an HTTP(S) entry, the scheme and host[:port] as `kata daemon
	// locate` prints them, without userinfo, path, query or fragment. For a
	// Unix socket entry it is the absolute unix:// URL as configured. It is
	// empty for a local entry and for a relative socket path or unparsable URL.
	URL string
	// Certificate is the configured PEM trust bundle. Empty uses system roots.
	Certificate string
	// Home is the pinned local profile's KATA_HOME. Empty for any other entry.
	Home string
	// InstanceUID is the pinned local profile's expected database instance
	// UID. Empty for any other entry.
	InstanceUID string
	// AllowInsecure reports the entry's allow_insecure setting.
	AllowInsecure bool
	// TokenSource names the static selector or credential_provider, or none.
	// Listing neither runs helpers nor discloses their arguments.
	TokenSource TokenSource
	// HasToken reports that the entry has a credential source.
	// Credential files and environment variables are not read.
	HasToken bool
	// Active reports that active_daemon names this entry.
	Active bool
}

// DaemonCatalog returns the daemon catalog in file order. A missing config file
// yields no entries; an invalid catalog returns kata's configuration error.
func DaemonCatalog() ([]CatalogDaemon, error) {
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return nil, err
	}
	daemons := make([]CatalogDaemon, 0, len(cfg.Daemons))
	for _, d := range cfg.Daemons {
		var certificate string
		if d.Certificate != nil {
			certificate = *d.Certificate
		}
		daemons = append(daemons, CatalogDaemon{
			Certificate:   certificate,
			Name:          d.Name,
			Local:         d.Local,
			Endpoint:      d.DisplayEndpoint(),
			URL:           d.CredentialFreeURL(),
			Home:          d.Home,
			InstanceUID:   d.InstanceUID,
			AllowInsecure: d.AllowInsecure,
			TokenSource:   TokenSource(d.TokenKind()),
			HasToken:      d.HasClientToken(),
			Active:        d.Name == cfg.ActiveDaemon,
		})
	}
	return daemons, nil
}
