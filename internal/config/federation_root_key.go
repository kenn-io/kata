package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/secretref"
)

// ReadRootSigningKey reads the private local root signing key. A missing
// file returns an error matching os.ErrNotExist and is never created here.
// Keys are not part of ordinary backups or transport records.
func ReadRootSigningKey(path string) (ed25519.PrivateKey, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("root signing key requires an absolute path")
	}
	// secretref errors do not match os.ErrNotExist and its size bound is larger.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 256 {
		return nil, errors.New("root signing key must be a small owner-only regular file")
	}
	secret, err := secretref.Ref{File: path}.Resolve()
	if err != nil {
		return nil, fmt.Errorf("root signing key: %w", err)
	}
	return decodeRootSigningKey(secret.Value)
}

// LoadOrCreateRootSigningKey reads the local root signing key, creating a new
// one only when the file is missing. An existing file is never replaced.
func LoadOrCreateRootSigningKey(path string) (ed25519.PrivateKey, error) {
	key, err := ReadRootSigningKey(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	secret, err := secretref.EnsureFile(path, func() (string, error) {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(private.Seed()), nil
	})
	if err != nil {
		return nil, fmt.Errorf("root signing key: %w", err)
	}
	return decodeRootSigningKey(secret.Value)
}

func decodeRootSigningKey(encoded string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid root signing key encoding")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
