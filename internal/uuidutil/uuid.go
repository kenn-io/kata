// Package uuidutil normalizes plain UUIDs used as provider identities.
package uuidutil

import (
	"strings"

	"go.kenn.io/kata/internal/lazyre"
)

var pattern = lazyre.New(`^(?:[0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

// Canonical accepts compact or hyphenated UUIDs and returns their canonical form.
func Canonical(value string) (string, bool) {
	if !pattern.MatchString(value) {
		return "", false
	}
	s := strings.ToLower(strings.ReplaceAll(value, "-", ""))
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:], true
}
