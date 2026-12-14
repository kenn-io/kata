package config

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"unicode"

	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/lazyre"
)

// RoamResearchSyncConfig pins the desktop listener and graph authorized to
// receive the daemon's bearer. No binding selects a credential destination.
type RoamResearchSyncConfig struct {
	Graph     string `toml:"graph"`
	Transport string `toml:"transport"`
	Endpoint  string `toml:"endpoint"`
	TokenEnv  string `toml:"token_env"`
}

var roamGraphName = lazyre.New(`^[a-zA-Z0-9_-]+$`)

// NormalizeRoamResearchSyncConfig checks the destination without opening Desktop.
func NormalizeRoamResearchSyncConfig(c RoamResearchSyncConfig) (RoamResearchSyncConfig, error) {
	c.TokenEnv = strings.TrimSpace(c.TokenEnv)
	if c.TokenEnv == "" {
		c.TokenEnv = "KATA_ROAM_RESEARCH_TOKEN"
	}
	if !environmentNamePattern.MatchString(c.TokenEnv) {
		return c, errors.New("roam_research_sync.token_env must name an environment variable")
	}
	c.Graph = strings.TrimSpace(c.Graph)
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	expectedPath := ""
	switch c.Transport {
	case "", "local":
		c.Transport = "local"
		if c.Endpoint == "" {
			c.Endpoint = "http://127.0.0.1:3333"
		}
		if c.Graph != "" && !roamGraphName.MatchString(c.Graph) {
			return c, errors.New("roam_research_sync.graph must contain only letters, digits, underscores or hyphens")
		}
	case "mcp":
		expectedPath = "/mcp"
		if strings.IndexFunc(c.Graph, func(r rune) bool { return !unicode.IsPrint(r) }) != -1 {
			return c, errors.New("roam_research_sync.graph must be printable")
		}
	default:
		return c, errors.New("roam_research_sync.transport must be local or mcp")
	}
	canonical, err := httpurl.CanonicalHTTPBaseURL(c.Endpoint)
	u, parseErr := url.Parse(c.Endpoint)
	if err != nil || parseErr != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || strings.TrimRight(u.EscapedPath(), "/") != expectedPath || strings.HasSuffix(u.Host, ":") {
		return c, errors.New("roam_research_sync.endpoint must be a literal loopback HTTP origin for local or a loopback HTTP URL ending in /mcp for mcp")
	}
	c.Endpoint = canonical
	return c, nil
}
