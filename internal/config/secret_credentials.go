package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/safefileio"

	"go.kenn.io/kata/internal/credentialfile"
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
	if file = strings.TrimSpace(file); file != "" {
		source = "file"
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
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("file home directory is unavailable")
		}
		// Joining would clean .. before the trusted walk sees what precedes it.
		path = home + path[1:]
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("must use an absolute path or ~/ path")
	}
	f, err := safefileio.OpenSecretFile(path)
	if err != nil {
		// The open error can name the path, so report a fixed reason.
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", errors.New("file is missing")
		case errors.Is(err, fs.ErrPermission):
			return "", errors.New("file is unreadable")
		case errors.Is(err, safefileio.ErrWritableParent):
			return "", errors.New("parent directory is writable by group or others")
		}
		return "", errors.New("file must be a regular file with trusted ownership, trusted permissions and parents")
	}
	defer func() { _ = f.Close() }()
	if err := credentialfile.CheckRootExposure(f, path); err != nil {
		return "", err
	}
	// Bound the read, since the file may grow.
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return "", errors.New("file is unreadable")
	}
	if len(data) > 64<<10 {
		return "", errors.New("file exceeds 64 KiB")
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", errors.New("file is empty")
	}
	if strings.ContainsRune(key, 0) {
		return "", errors.New("secret contains a NUL byte")
	}
	return key, nil
}
