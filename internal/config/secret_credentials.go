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
// Reason never names the source, so it may reach clients that must not learn
// daemon-host paths or environment variable names.
type CredentialSourceError struct {
	Source string
	Reason string
}

// Error leaves out a file source's path.
func (e *CredentialSourceError) Error() string {
	source := e.Source
	if strings.HasPrefix(source, "file:") {
		source = "file"
	}
	return fmt.Sprintf("%v: %s: %s", ErrCredentialSource, source, e.Reason)
}

func (e *CredentialSourceError) Unwrap() error { return ErrCredentialSource }

// ResolveSecret selects inline > file > named environment variable. An unusable
// selected source is a *CredentialSourceError, never a reason to fall back.
// Source is safe to log.
func ResolveSecret(inline, file, env string) (key, source string, err error) {
	if key = strings.TrimSpace(inline); key != "" {
		return key, "inline", nil
	}
	if file = strings.TrimSpace(file); file != "" {
		source = "file:" + file
		key, err = readSecretFile(file)
		if err != nil {
			return "", source, &CredentialSourceError{Source: source, Reason: err.Error()}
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
