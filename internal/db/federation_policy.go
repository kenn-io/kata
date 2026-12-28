package db

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
)

// NewFederationToken returns a cryptographically random enrollment secret.
func NewFederationToken() (string, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate federation token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(value[:]), nil
}

// SameOptionalInt64 reports whether both values are unset or equal.
func SameOptionalInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
