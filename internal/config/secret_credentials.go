package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/secretref"
)

// CredentialSourceError reports why the selected source cannot supply a key.
// Source is "file" or "env:NAME", never a file path, and Reason names neither,
// so health and doctor output cannot show where a secret file lives.
type CredentialSourceError struct {
	Source string
	Reason string
}

func (e *CredentialSourceError) Error() string {
	return fmt.Sprintf("%v: %s: %s", ErrCredentialSource, e.Source, e.Reason)
}

func (e *CredentialSourceError) Unwrap() error { return ErrCredentialSource }

// ResolveSecret selects inline > file > named environment variable. An unusable
// selected source is a *CredentialSourceError, never a reason to fall back.
// Source is safe to log.
func ResolveSecret(inline, file, env string) (key, source string, err error) {
	if key = strings.TrimSpace(inline); key != "" {
		return key, "inline", nil
	}
	if strings.TrimSpace(file) != "" {
		source = "file:" + file
		key, err = readSecretFile(file)
		if err != nil {
			return "", source, &CredentialSourceError{Source: "file", Reason: err.Error()}
		}
		return key, source, nil
	}
	if env = strings.TrimSpace(env); env != "" {
		source = "env:" + env
		key = strings.TrimSpace(os.Getenv(env))
		if key == "" {
			return "", source, &CredentialSourceError{Source: source, Reason: "environment variable is unset or empty"}
		}
		return key, source, nil
	}
	return "", "none", nil
}

func readSecretFile(path string) (string, error) {
	// secretref trims the path, which would open a different file.
	if strings.TrimSpace(path) != path {
		return "", errors.New("path must not start or end with whitespace")
	}
	if path != "~" && !strings.HasPrefix(path, "~/") && !filepath.IsAbs(path) {
		return "", errors.New("must use an absolute path or ~/ path")
	}
	secret, err := secretref.Ref{File: path}.Resolve()
	if err != nil {
		if sourceErr, ok := errors.AsType[*secretref.SourceError](err); ok {
			return "", errors.New(sourceErr.Reason)
		}
		return "", err
	}
	return strings.TrimSpace(secret.Value), nil
}
