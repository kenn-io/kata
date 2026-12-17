package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/uid"
)

var fileEvidenceAliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// ValidFileEvidenceSourceAlias reports whether alias is a portable source name.
func ValidFileEvidenceSourceAlias(alias string) bool {
	return fileEvidenceAliasPattern.MatchString(alias)
}

// FileEvidenceSource configures an operator-owned local root or remote resolver.
type FileEvidenceSource struct {
	ResolverURL string   `toml:"resolver_url"`
	TokenFile   string   `toml:"token_file"`
	ProjectUIDs []string `toml:"project_uids"`
	Root        string   `toml:"root"`
	SHA256      bool     `toml:"sha256"`
}

// FileEvidenceConfig maps portable source aliases to allowed file sources.
type FileEvidenceConfig struct {
	Sources map[string]FileEvidenceSource `toml:"sources"`
}

// Validate checks source aliases and grants without touching the filesystem.
func (c FileEvidenceConfig) Validate() error {
	_, err := c.Canonicalized()
	return err
}

// Canonicalized validates all sources and returns a copy with canonical resolver URLs.
func (c FileEvidenceConfig) Canonicalized() (FileEvidenceConfig, error) {
	result := FileEvidenceConfig{Sources: make(map[string]FileEvidenceSource, len(c.Sources))}
	for alias, source := range c.Sources {
		if !ValidFileEvidenceSourceAlias(alias) {
			return FileEvidenceConfig{}, errors.New("file_evidence requires a valid source alias")
		}
		if source.ResolverURL == "" {
			if !filepath.IsAbs(source.Root) || source.TokenFile != "" || source.ProjectUIDs != nil {
				return FileEvidenceConfig{}, errors.New("local file_evidence requires an absolute root without remote settings")
			}
			result.Sources[alias] = source
			continue
		}
		if source.Root != "" || len(source.ProjectUIDs) == 0 {
			return FileEvidenceConfig{}, errors.New("remote file_evidence requires project_uids and no root")
		}
		for _, project := range source.ProjectUIDs {
			if !uid.Valid(project) || project != strings.ToUpper(project) {
				return FileEvidenceConfig{}, errors.New("file_evidence project_uids must be full uppercase project UIDs")
			}
		}
		if source.TokenFile != "" && !filepath.IsAbs(source.TokenFile) {
			return FileEvidenceConfig{}, errors.New("file_evidence token_file must be absolute")
		}
		endpoint, err := source.ResolverEndpoint()
		if err != nil {
			return FileEvidenceConfig{}, err
		}
		source.ResolverURL = endpoint
		result.Sources[alias] = source
	}
	return result, nil
}

// ResolverEndpoint pins validation and requests to the same canonical URL.
func (s FileEvidenceSource) ResolverEndpoint() (string, error) {
	if s.ResolverURL == "" {
		return "", nil
	}
	endpoint, err := httpurl.CanonicalHTTPBaseURL(s.ResolverURL)
	origin, trustErr := (BearerPolicy{}).OriginForBaseURL(endpoint)
	// BearerPolicy accepts this Unix-socket sentinel, but resolvers use network URLs.
	if err != nil || trustErr != nil || origin == "http://kata.invalid" {
		return "", errors.New("file_evidence resolver_url requires HTTPS or loopback HTTP without user info, query or fragment")
	}
	return endpoint, nil
}
