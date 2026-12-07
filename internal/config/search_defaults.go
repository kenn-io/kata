package config

import "fmt"

// ReadSearchDefaultStatus returns the invoking client's [search] default_status
// from <KATA_HOME>/config.toml: "" when unset, otherwise open, closed or all.
// Unlike ReadSearchConfig it does not resolve embeddings or environment
// overrides, so a client default never depends on daemon-only settings.
func ReadSearchDefaultStatus() (string, error) {
	var file struct {
		Search SearchConfig `toml:"search"`
	}
	path, err := decodeConfigSection("search", &file)
	if err != nil {
		return "", err
	}
	switch status := file.Search.DefaultStatus; status {
	case "", "open", "closed", "all":
		return status, nil
	}
	return "", fmt.Errorf("parse %s: search.default_status must be open, closed or all", path)
}
