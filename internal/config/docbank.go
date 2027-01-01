package config

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/kit/embedconfig"

	"go.kenn.io/kata/internal/httpurl"
)

// ErrDocbankPlainHTTP is returned for every plain-HTTP docbank.url that CanonicalEndpoint refuses
// with the configured trust: untrusted private hosts, public IPs, and malformed paths.
var ErrDocbankPlainHTTP = errors.New("docbank.url requires HTTPS except on loopback, or on a trusted private network with docbank.trust_private_network = true")

// DocbankConfig selects a vault shared by every issue reader and metadata writer
// served by this daemon. Folder placement is organization, not authorization.
type DocbankConfig struct {
	// Local finds the Docbank on this machine through its runtime record instead of a configured URL.
	Local bool `toml:"local"`
	// Home pins the local Docbank vault directory when Local is true, ignoring
	// DOCBANK_HOME so restarts and reboots always connect to the approved vault.
	Home       string `toml:"home"`
	URL        string `toml:"url"`
	APIKey     string `toml:"api_key"`
	APIKeyFile string `toml:"api_key_file"`
	APIKeyEnv  string `toml:"api_key_env"`
	Folder     string `toml:"folder"`
	// TrustPrivateNetwork allows plain HTTP to a private address or a host name,
	// such as a container name on a private network the operator trusts.
	TrustPrivateNetwork bool `toml:"trust_private_network"`
}

// Enabled reports whether an operator configured a Docbank endpoint or selected the local one.
func (c DocbankConfig) Enabled() bool { return c.URL != "" || c.Local }

// UsesLocal reports whether the local Docbank is selected without a configured URL.
func (c DocbankConfig) UsesLocal() bool { return c.Local && c.URL == "" }

// NormalizeDocbankConfig applies daemon defaults and validates without reading secrets.
func NormalizeDocbankConfig(c DocbankConfig) (DocbankConfig, error) {
	err := normalizeDocbank(&c)
	return c, err
}

// ParseDocbankFile reads [docbank] as written, without environment overrides or defaults.
func ParseDocbankFile(data []byte) (DocbankConfig, error) {
	var file struct {
		Docbank DocbankConfig `toml:"docbank"`
	}
	err := decodeSectionData(data, "docbank", &file)
	return file.Docbank, err
}

// ResolveKey reads the selected secret on every request, permitting key rotation.
func (c DocbankConfig) ResolveKey() (string, error) {
	key, _, err := ResolveSecret(c.APIKey, c.APIKeyFile, c.APIKeyEnv)
	if err != nil {
		return "", fmt.Errorf("docbank: %w", err)
	}
	if key == "" {
		return "", fmt.Errorf("docbank: API key is required")
	}
	return key, nil
}
func normalizeDocbank(c *DocbankConfig) error {
	rawHome := c.Home
	if strings.ContainsFunc(rawHome, unicode.IsControl) {
		return fmt.Errorf("docbank.home must not contain control characters")
	}
	c.Home = strings.TrimSpace(rawHome)
	if rawHome != "" && c.Home == "" {
		return fmt.Errorf("docbank.home must not be blank")
	}
	c.URL = strings.TrimSpace(c.URL)
	c.Folder = strings.TrimSpace(c.Folder)
	if c.Folder == "" {
		c.Folder = "/kata"
	}
	if !strings.HasPrefix(c.Folder, "/") || path.Clean(c.Folder) != c.Folder || strings.ContainsAny(c.Folder, `\`) || strings.ContainsFunc(c.Folder, unicode.IsControl) {
		return fmt.Errorf("docbank.folder must be a clean absolute path")
	}
	if c.Home != "" {
		if !c.Local {
			return fmt.Errorf("docbank.home requires docbank.local = true")
		}
		expanded, err := expandHome(c.Home)
		if err != nil {
			return fmt.Errorf("docbank.home: %w", err)
		}
		if !filepath.IsAbs(expanded) {
			return fmt.Errorf("docbank.home must be an absolute path or start with ~/")
		}
		// Preserve parent traversal segments until symlinks are resolved at discovery time.
		if !slices.Contains(strings.Split(filepath.ToSlash(expanded), "/"), "..") {
			expanded = filepath.Clean(expanded)
		}
		c.Home = expanded
	}
	if !c.Enabled() || c.UsesLocal() {
		return nil
	}
	base, err := httpurl.CanonicalHTTPBaseURL(c.URL)
	if err != nil {
		return fmt.Errorf("docbank.url: %w", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("docbank.url is invalid")
	}
	// kit's embedconfig.CanonicalEndpoint states the plaintext rule every kenn-io integration shares.
	if u.Scheme == "http" {
		if _, err := embedconfig.CanonicalEndpoint(base, c.TrustPrivateNetwork); err != nil {
			return ErrDocbankPlainHTTP
		}
	}
	c.URL = base
	if strings.TrimSpace(c.APIKey) == "" && strings.TrimSpace(c.APIKeyFile) == "" && strings.TrimSpace(c.APIKeyEnv) == "" {
		return fmt.Errorf("docbank: API key is required")
	}
	return nil
}
