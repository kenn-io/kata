package config

import (
	"errors"
	"path/filepath"
	"regexp"
)

var fileEvidenceAliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// ValidFileEvidenceSourceAlias reports whether alias is a portable source name.
func ValidFileEvidenceSourceAlias(alias string) bool {
	return fileEvidenceAliasPattern.MatchString(alias)
}

// FileEvidenceSource configures one operator-owned local root directory.
type FileEvidenceSource struct {
	Root   string `toml:"root"`
	SHA256 bool   `toml:"sha256"`
}

// FileEvidenceConfig maps portable source aliases to allowed local roots.
type FileEvidenceConfig struct {
	Sources map[string]FileEvidenceSource `toml:"sources"`
}

// Validate checks source aliases and roots without touching the filesystem.
func (c FileEvidenceConfig) Validate() error {
	for alias, source := range c.Sources {
		if !ValidFileEvidenceSourceAlias(alias) || source.Root == "" || !filepath.IsAbs(source.Root) {
			return errors.New("file_evidence sources require valid aliases and an absolute root path")
		}
	}
	return nil
}
