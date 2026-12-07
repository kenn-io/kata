package config

import (
	"fmt"
	"net"
	"strings"
)

// DefaultGitLabSyncTokenEnv names the explicit daemon GitLab token variable.
const DefaultGitLabSyncTokenEnv = "KATA_GITLAB_TOKEN" // #nosec G101 -- environment variable name, not a credential value.

// DefaultGitLabSyncTokenHost is the only host that receives the env token by default.
const DefaultGitLabSyncTokenHost = "gitlab.com"

// GitLabSyncConfig is the [gitlab_sync] block of <KATA_HOME>/config.toml. It
// names a credential source; bindings never carry token material.
type GitLabSyncConfig struct {
	TokenEnv  string `toml:"token_env"`
	TokenHost string `toml:"token_host"`
}

// NormalizeGitLabSyncConfig defaults and validates without resolving secrets.
func NormalizeGitLabSyncConfig(c GitLabSyncConfig) (GitLabSyncConfig, error) {
	c.TokenEnv = strings.TrimSpace(c.TokenEnv)
	if c.TokenEnv == "" {
		c.TokenEnv = DefaultGitLabSyncTokenEnv
	}
	if !environmentNamePattern.MatchString(c.TokenEnv) {
		return GitLabSyncConfig{}, fmt.Errorf("gitlab_sync.token_env must name an environment variable")
	}
	c.TokenHost = strings.ToLower(strings.TrimSpace(c.TokenHost))
	if c.TokenHost == "" {
		c.TokenHost = DefaultGitLabSyncTokenHost
	}
	if !ValidGitLabHost(c.TokenHost) {
		return GitLabSyncConfig{}, fmt.Errorf("gitlab_sync.token_host must be a bare host name with an optional port")
	}
	return c, nil
}

// ValidGitLabHost accepts a lowercase DNS name or IP with an optional port and
// rejects schemes, paths, credentials, and whitespace.
func ValidGitLabHost(host string) bool {
	if host == "" || host != strings.ToLower(host) || strings.ContainsAny(host, "/\\@?#%[] \t\r\n") {
		return false
	}
	name := host
	if h, port, err := net.SplitHostPort(host); err == nil {
		if port == "" || strings.Trim(port, "0123456789") != "" || len(port) > 5 {
			return false
		}
		name = h
	} else if strings.Contains(host, ":") {
		return false
	}
	if name == "" || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	return strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789.-") == ""
}
