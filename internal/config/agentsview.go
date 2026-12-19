package config

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
)

// AgentsViewConfig selects the serving daemon's optional usage source.
type AgentsViewConfig struct {
	URL        string   `toml:"url"`
	BrowserURL string   `toml:"browser_url"`
	FormerURLs []string `toml:"former_urls"`
	TokenFile  string   `toml:"token_file"`
	TokenEnv   string   `toml:"token_env"`
}

// ResolvedAgentsView contains validated targets and a startup-resolved secret.
type ResolvedAgentsView struct {
	URL, BrowserURL, Token string
	FormerURLs             []string
}

// Enabled reports whether a usage source is configured.
func (c ResolvedAgentsView) Enabled() bool { return c.URL != "" }

// Resolve leaves a partially configured, disabled source untouched, including
// its secret. Errors exclude credential values and unsafe URL input.
func (c AgentsViewConfig) Resolve(ctx context.Context, trustPrivate bool) (ResolvedAgentsView, error) {
	if err := ctx.Err(); err != nil {
		return ResolvedAgentsView{}, err
	}
	base := ""
	if strings.TrimSpace(c.URL) == "" {
		if len(c.FormerURLs) == 0 {
			return ResolvedAgentsView{}, nil
		}
	} else {
		var err error
		base, err = httpurl.CanonicalHTTPBaseURL(c.URL)
		if err != nil {
			return ResolvedAgentsView{}, errors.New("[agentsview] invalid URL")
		}
		if _, err = (BearerPolicy{TrustPrivateNetwork: trustPrivate}).OriginForBaseURL(base); err != nil {
			return ResolvedAgentsView{}, errors.New("[agentsview] URL is not a permitted bearer target")
		}
	}
	browser := strings.TrimSpace(c.BrowserURL)
	if browser == "" {
		browser = base
	}
	if browser == "" {
		return ResolvedAgentsView{}, errors.New("[agentsview] former_urls requires browser_url or url")
	}
	browser, err := httpurl.CanonicalHTTPBaseURL(browser)
	if err != nil {
		return ResolvedAgentsView{}, errors.New("[agentsview] invalid browser URL")
	}
	former := make([]string, 0, len(c.FormerURLs))
	for _, value := range c.FormerURLs {
		base, err := httpurl.CanonicalHTTPBaseURL(value)
		if err != nil {
			return ResolvedAgentsView{}, errors.New("[agentsview] invalid former URL")
		}
		former = append(former, base)
	}
	if base == "" {
		return ResolvedAgentsView{BrowserURL: browser, FormerURLs: former}, nil
	}
	token, _, err := ResolveSecret("", c.TokenFile, c.TokenEnv)
	source := "token_env"
	if strings.TrimSpace(c.TokenFile) != "" {
		source = "token_file"
	}
	if err != nil {
		if credentialErr, ok := errors.AsType[*CredentialSourceError](err); ok {
			return ResolvedAgentsView{}, fmt.Errorf("[agentsview] %w", &CredentialSourceError{Source: source, Reason: credentialErr.Reason})
		}
		return ResolvedAgentsView{}, fmt.Errorf("[agentsview] %w", &CredentialSourceError{Source: source, Reason: "cannot resolve credential"})
	}
	if !validHTTPHeaderValue(token) {
		return ResolvedAgentsView{}, fmt.Errorf("[agentsview] %w", &CredentialSourceError{Source: source, Reason: "credential contains invalid HTTP header bytes"})
	}
	return ResolvedAgentsView{URL: base, BrowserURL: browser, Token: token, FormerURLs: former}, nil
}

// validHTTPHeaderValue rejects control bytes other than HTAB and DEL, matching
// RFC 9110 header field-value validation without pulling golang.org/x/net into
// pkg/client's dependency graph.
func validHTTPHeaderValue(s string) bool {
	for i := range len(s) {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}
