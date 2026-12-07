package config

import (
	"errors"
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// ReadSearchDefaultStatus returns the invoking client's [search] default_status
// from <KATA_HOME>/config.toml: "" when unset, otherwise open, closed or all.
// It reads only that key, so daemon-only settings such as [search.embeddings]
// never affect a client default; the daemon skips this key in its own decoding.
func ReadSearchDefaultStatus() (string, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var file struct {
		Search struct {
			DefaultStatus any `toml:"default_status"`
		} `toml:"search"`
	}
	if _, err := toml.Decode(string(data), &file); err != nil {
		return "", fmt.Errorf("parse %s: %w", path, err)
	}
	switch status := file.Search.DefaultStatus.(type) {
	case nil:
		return "", nil
	case string:
		switch status {
		case "", "open", "closed", "all":
			return status, nil
		}
	}
	return "", fmt.Errorf("parse %s: search.default_status must be open, closed or all", path)
}
