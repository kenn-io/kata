// Package uuidutil normalizes plain UUIDs used as provider identities.
package uuidutil

import "uuid"

// Canonical accepts compact or hyphenated UUIDs and returns their canonical form.
func Canonical(value string) (string, bool) {
	id, err := uuid.Parse(uuidInput(value))
	if err != nil {
		return "", false
	}
	return id.String(), true
}

func uuidInput(value string) string {
	switch len(value) {
	case 32:
		return value[:8] + "-" + value[8:12] + "-" + value[12:16] + "-" + value[16:20] + "-" + value[20:]
	case 36:
		return value
	default:
		return ""
	}
}
